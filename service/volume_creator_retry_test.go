/*
 Copyright © 2026 Dell Inc. or its subsidiaries. All Rights Reserved.

 Licensed under the Apache License, Version 2.0 (the "License");
 you may not use this file except in compliance with the License.
 You may obtain a copy of the License at
      http://www.apache.org/licenses/LICENSE-2.0
 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
*/

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/dell/csi-powermax/v2/pkg/symmetrix/mocks"
	pmax "github.com/dell/gopowermax/v2"
	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestU4P104VolumeCreator_CreateFromSnapshotRejectsIncompleteCopy(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const (
		symmetrixID = "000197900049"
		sourceDevID = "00SRC"
		snapshot    = "mysnap"
	)
	creator, client := newSnapshotCreator(ctrl, symmetrixID, nil)
	client.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, sourceDevID, snapshot).
		Return(mockSnapshotInfo(snapshot), nil)
	client.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).
		Return(&types.CreateVolumesResponse{
			Summary: types.ResponseSummary{Total: 1, Succeeded: 1},
			Results: types.CreateVolumesResults{
				Result: []types.CreateVolumeResponseItem{{
					Status: "success",
					Volume: &types.VolumeRefResponse{ID: "00TARGET"},
					Steps: []types.ResponseStep{{
						Description: "Copy snapshot data to target volume",
						Status:      "in_progress",
						Result:      "pending",
					}},
				}},
			},
		}, nil)
	// The incomplete target is now removed; the array reports it as already gone.
	client.EXPECT().GetVolumeByID(gomock.Any(), symmetrixID, "00TARGET").Return(nil, errors.New(cannotBeFound))

	req := &csi.CreateVolumeRequest{
		Name:          "retry-copy-vol",
		CapacityRange: &csi.CapacityRange{RequiredBytes: 1073741824},
		Parameters:    map[string]string{StoragePoolParam: "SRP_1"},
		VolumeContentSource: &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Snapshot{
				Snapshot: &csi.VolumeContentSource_SnapshotSource{
					SnapshotId: csiSnapshotID(snapshot, symmetrixID, sourceDevID),
				},
			},
		},
	}

	resp, err := creator.Create(context.Background(), req)

	assert.Nil(t, resp)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Contains(t, err.Error(), "content copy is incomplete")
}

func TestValidateContentSourceResultRejectsIncompleteCopy(t *testing.T) {
	result := types.CreateVolumeResponseItem{
		Status: "success",
		Steps: []types.ResponseStep{{
			Description: "Copy snapshot data to target volume",
			Status:      "in_progress",
			Result:      "pending",
		}},
	}
	contentSource := &csi.VolumeContentSource{
		Type: &csi.VolumeContentSource_Snapshot{
			Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: "snapshot-id"},
		},
	}

	err := validateContentSourceResult(result, contentSource)

	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Contains(t, err.Error(), "content copy is incomplete")
}

func TestValidateContentSourceResultAcceptsCompletedCopy(t *testing.T) {
	result := types.CreateVolumeResponseItem{
		Status: "success",
		Steps: []types.ResponseStep{{
			Description: "Copy snapshot data to target volume",
			Status:      "completed",
		}},
	}
	contentSource := &csi.VolumeContentSource{
		Type: &csi.VolumeContentSource_Volume{
			Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: "volume-id"},
		},
	}

	assert.NoError(t, validateContentSourceResult(result, contentSource))
}

func TestValidateContentSourceResultIgnoresNonCopySteps(t *testing.T) {
	result := types.CreateVolumeResponseItem{
		Status: "success",
		Steps: []types.ResponseStep{{
			Description: "Add target to storage group",
			Status:      "in_progress",
		}},
	}
	contentSource := &csi.VolumeContentSource{
		Type: &csi.VolumeContentSource_Snapshot{
			Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: "snapshot-id"},
		},
	}

	assert.NoError(t, validateContentSourceResult(result, contentSource))
}

// ---------------------------------------------------------------------------
// Partial snapshot/clone copy recovery (defect #1093)
// ---------------------------------------------------------------------------

const partialTargetDevID = "001A4"

func partialCopyResponse(devID, copyMessage string) *types.CreateVolumesResponse {
	return &types.CreateVolumesResponse{
		HTTPStatusCode: http.StatusPartialContent,
		Summary:        types.ResponseSummary{Total: 1, PartiallySucceeded: 1},
		Results: types.CreateVolumesResults{
			Result: []types.CreateVolumeResponseItem{{
				Status: statusPartialSuccess,
				Volume: &types.VolumeRefResponse{ID: devID, Identifier: "csi--retry-vol"},
				Messages: &types.ResponseMessages{
					Message: []types.ResponseMessage{{Code: "0x020e0102", Severity: "Error", Message: copyMessage}},
				},
				Steps: []types.ResponseStep{
					{Status: "success", Description: "Create [1] volume, add volume to storage group, and set identifier"},
					{Status: "failed", Description: "Copy Data from snapshot [111775356673](00143)"},
				},
			}},
		},
	}
}

func successCreateResponse(devID string) *types.CreateVolumesResponse {
	return &types.CreateVolumesResponse{
		HTTPStatusCode: http.StatusOK,
		Summary:        types.ResponseSummary{Total: 1, Succeeded: 1},
		Results: types.CreateVolumesResults{
			Result: []types.CreateVolumeResponseItem{{
				Status:       "success",
				Volume:       &types.VolumeRefResponse{ID: devID, Identifier: "csi--retry-vol"},
				StorageGroup: &types.StorageGroupRefResponse{ID: "csi--Optimized-SRP_1-SG"},
			}},
		},
	}
}

// cleanupDeps records the partial-target cleanup performed by the creator.
type cleanupDeps struct {
	snapshotDeps
	errs  []error
	calls []string
}

func (d *cleanupDeps) deleteVolume(_ context.Context, _, symID, volName, devID, _ string, _ pmax.Pmax) error {
	d.calls = append(d.calls, symID+"/"+devID+"/"+volName)
	if len(d.errs) == 0 {
		return nil
	}
	err := d.errs[0]
	if len(d.errs) > 1 {
		d.errs = d.errs[1:]
	}
	return err
}

func fastCleanupRetries(t *testing.T) {
	t.Helper()
	oldDelay, oldAttempts := partialTargetCleanupDelay, partialTargetCleanupAttempts
	partialTargetCleanupDelay = 0
	t.Cleanup(func() { partialTargetCleanupDelay, partialTargetCleanupAttempts = oldDelay, oldAttempts })
}

func resetPendingPartialTargets(t *testing.T) {
	t.Helper()
	old := pendingPartialTargets
	pendingPartialTargets = &stalePartialTargets{}
	t.Cleanup(func() { pendingPartialTargets = old })
}

func newCleanupCreator(ctrl *gomock.Controller, symmetrixID string, errs ...error) (*u4p104VolumeCreator, *mocks.MockPmaxClient, *cleanupDeps) {
	mc := mocks.NewMockPmaxClient(ctrl)
	deps := &cleanupDeps{snapshotDeps: snapshotDeps{service: &service{}}, errs: errs}
	return &u4p104VolumeCreator{s: deps, pmaxClient: mc, pmaxClient104: mc, symmetrixID: symmetrixID}, mc, deps
}

func snapshotCreateRequest(symmetrixID, srcDevID, snapName string) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name:          "retry-vol",
		CapacityRange: &csi.CapacityRange{RequiredBytes: 1073741824},
		Parameters:    map[string]string{StoragePoolParam: "SRP_1", ServiceLevelParam: "Optimized"},
		VolumeContentSource: &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Snapshot{
				Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: csiSnapshotID(snapName, symmetrixID, srcDevID)},
			},
		},
	}
}

func TestU4P104VolumeCreator_PartialSnapshotCopyRemovesTargetAndRetrySucceeds(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const (
		symmetrixID = "000197900049"
		srcDevID    = "00SRC"
		snapName    = "mysnap"
	)
	resetPendingPartialTargets(t)
	creator, mc, deps := newCleanupCreator(ctrl, symmetrixID)

	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, srcDevID, snapName).Return(mockSnapshotInfo(snapName), nil).Times(2)
	gomock.InOrder(
		mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).
			Return(partialCopyResponse(partialTargetDevID, "Unable to acquire the Symmetrix device lock"),
				errors.New("create volumes failed: none succeeded (total=1)")),
		mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).
			Return(successCreateResponse("001A5"), nil),
	)

	req := snapshotCreateRequest(symmetrixID, srcDevID, snapName)

	resp, err := creator.Create(context.Background(), req)
	assert.Nil(t, resp)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Contains(t, err.Error(), "unpopulated device "+partialTargetDevID+" was removed")
	assert.Contains(t, err.Error(), "Unable to acquire the Symmetrix device lock")
	assert.Equal(t, []string{symmetrixID + "/" + partialTargetDevID + "/csi--retry-vol"}, deps.calls)

	resp, err = creator.Create(context.Background(), req)
	assert.NoError(t, err)
	assert.Contains(t, resp.Volume.VolumeId, "001A5")
	assert.Equal(t, req.GetVolumeContentSource(), resp.Volume.ContentSource)
	assert.Len(t, deps.calls, 1, "a successful create must not trigger cleanup")
}

func TestU4P104VolumeCreator_PartialCopyCleanupRetriesThenSucceeds(t *testing.T) {
	fastCleanupRetries(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	resetPendingPartialTargets(t)
	creator, mc, deps := newCleanupCreator(ctrl, symmetrixID, errors.New("rename failed"), nil)
	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).
		Return(partialCopyResponse(partialTargetDevID, "The handle argument is invalid"), errors.New("none succeeded"))

	_, err := creator.Create(context.Background(), snapshotCreateRequest(symmetrixID, "00SRC", "mysnap"))

	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Len(t, deps.calls, 2)
}

func TestU4P104VolumeCreator_PartialCopyCleanupFailureIsReported(t *testing.T) {
	fastCleanupRetries(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	resetPendingPartialTargets(t)
	creator, mc, deps := newCleanupCreator(ctrl, symmetrixID, errors.New("array busy"))
	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).
		Return(partialCopyResponse(partialTargetDevID, "The handle argument is invalid"), errors.New("none succeeded"))

	resp, err := creator.Create(context.Background(), snapshotCreateRequest(symmetrixID, "00SRC", "mysnap"))

	assert.Nil(t, resp)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Contains(t, err.Error(), "could not be removed: array busy")
	assert.Len(t, deps.calls, partialTargetCleanupAttempts)
	recorded, ok := pendingPartialTargets.get(creator.partialTargetKey("csi--retry-vol"))
	assert.True(t, ok, "the unremovable target must be remembered")
	assert.Equal(t, partialTargetDevID, recorded)
}

func TestU4P104VolumeCreator_PartialCopyWithoutCleanerIsReported(t *testing.T) {
	resetPendingPartialTargets(t)
	creator := &u4p104VolumeCreator{s: &mockU4P104ServiceDeps{}, symmetrixID: "000197900049"}

	err := creator.recoverPartialContentSource(context.Background(), "vol", "csi--vol", partialTarget{deviceID: partialTargetDevID, reason: "copy failed"})

	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Contains(t, err.Error(), "cleanup is not supported")
	_, recorded := pendingPartialTargets.get(creator.partialTargetKey("csi--vol"))
	assert.False(t, recorded, "a target that can never be cleaned must not block later requests")
}

func TestU4P104VolumeCreator_PartialResultWithoutContentSourceIsNotRemoved(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	resetPendingPartialTargets(t)
	creator, mc, deps := newCleanupCreator(ctrl, symmetrixID)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).
		Return(partialCopyResponse(partialTargetDevID, "some failure"), errors.New("none succeeded"))

	resp, err := creator.Create(context.Background(), &csi.CreateVolumeRequest{
		Name:          "plain-vol",
		CapacityRange: &csi.CapacityRange{RequiredBytes: 1073741824},
		Parameters:    map[string]string{StoragePoolParam: "SRP_1", ServiceLevelParam: "Optimized"},
	})

	assert.Nil(t, resp)
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Empty(t, deps.calls, "a volume without a content source holds no data to lose and must not be removed")
}

func TestU4P104VolumeCreator_NonPartialFailureWithContentSourceKeepsClassification(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	resetPendingPartialTargets(t)
	creator, mc, deps := newCleanupCreator(ctrl, symmetrixID)
	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).
		Return(nil, errors.New("No Snapshot found"))

	_, err := creator.Create(context.Background(), snapshotCreateRequest(symmetrixID, "00SRC", "mysnap"))

	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Empty(t, deps.calls)
}

func TestPartialContentSourceTarget(t *testing.T) {
	partial := partialCopyResponse(partialTargetDevID, "Unable to acquire the Symmetrix device lock")

	noCreateStep := partialCopyResponse(partialTargetDevID, "x")
	noCreateStep.Results.Result[0].Steps = noCreateStep.Results.Result[0].Steps[1:]

	failedStatus := partialCopyResponse(partialTargetDevID, "x")
	failedStatus.Results.Result[0].Status = "failed"

	noVolume := partialCopyResponse(partialTargetDevID, "x")
	noVolume.Results.Result[0].Volume = nil

	emptyID := partialCopyResponse("", "x")

	tests := []struct {
		name string
		resp *types.CreateVolumesResponse
		want bool
	}{
		{name: "nil response", resp: nil},
		{name: "no results", resp: &types.CreateVolumesResponse{}},
		{name: "partial success with created target", resp: partial, want: true},
		{name: "array did not report creating the volume", resp: noCreateStep},
		{name: "hard failure is not a partial target", resp: failedStatus},
		{name: "no volume object", resp: noVolume},
		{name: "empty device id", resp: emptyID},
		{name: "successful result", resp: successCreateResponse("001A4")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			target, ok := partialContentSourceTarget(tc.resp)
			assert.Equal(t, tc.want, ok)
			if tc.want {
				assert.Equal(t, partialTargetDevID, target.deviceID)
				assert.Contains(t, target.reason, "Copy Data from snapshot")
				assert.Contains(t, target.reason, "Unable to acquire the Symmetrix device lock")
			}
		})
	}
}

func TestLogCreateVolumesResponse(t *testing.T) {
	assert.NotPanics(t, func() {
		logCreateVolumesResponse(context.Background(), "vol", "000197900049", nil)
		logCreateVolumesResponse(context.Background(), "vol", "000197900049", partialCopyResponse(partialTargetDevID, "x"))
	})
}

func TestU4P104VolumeCreator_UnremovedPartialTargetIsRemovedBeforeRetry(t *testing.T) {
	fastCleanupRetries(t)
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const (
		symmetrixID = "000197900049"
		srcDevID    = "00SRC"
		snapName    = "mysnap"
	)
	creator, mc, deps := newCleanupCreator(ctrl, symmetrixID, errors.New("array busy"))
	req := snapshotCreateRequest(symmetrixID, srcDevID, snapName)

	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, srcDevID, snapName).Return(mockSnapshotInfo(snapName), nil).Times(2)
	gomock.InOrder(
		mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).
			Return(partialCopyResponse(partialTargetDevID, "The handle argument is invalid"), errors.New("none succeeded")),
		mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).
			Return(successCreateResponse("001A5"), nil),
	)

	_, err := creator.Create(context.Background(), req)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Len(t, deps.calls, partialTargetCleanupAttempts)

	deps.errs = nil
	resp, err := creator.Create(context.Background(), req)

	assert.NoError(t, err)
	assert.Contains(t, resp.Volume.VolumeId, "001A5")
	assert.Len(t, deps.calls, partialTargetCleanupAttempts+1, "the stale target must be removed before the array is asked to create again")
	assert.Contains(t, deps.calls[len(deps.calls)-1], partialTargetDevID)
	_, stillPending := pendingPartialTargets.get(creator.partialTargetKey("csi--retry-vol"))
	assert.False(t, stillPending)
}

func TestU4P104VolumeCreator_UnremovedPartialTargetBlocksRetryUntilRemoved(t *testing.T) {
	fastCleanupRetries(t)
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newCleanupCreator(ctrl, symmetrixID, errors.New("array busy"))
	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil).Times(2)
	// Exactly one CreateVolume: the retry that is refused must never reach the array,
	// because the array would answer with the existing blank device.
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).
		Return(partialCopyResponse(partialTargetDevID, "The handle argument is invalid"), errors.New("none succeeded")).Times(1)
	req := snapshotCreateRequest(symmetrixID, "00SRC", "mysnap")

	_, err := creator.Create(context.Background(), req)
	assert.Equal(t, codes.Unavailable, status.Code(err))

	resp, err := creator.Create(context.Background(), req)

	assert.Nil(t, resp)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Contains(t, err.Error(), "still awaiting removal")
	assert.Len(t, deps.calls, 2*partialTargetCleanupAttempts, "the guard must retry the removal")
	_, stillPending := pendingPartialTargets.get(creator.partialTargetKey("csi--retry-vol"))
	assert.True(t, stillPending, "the entry stays until the target is removed")
}

func TestU4P104VolumeCreator_StalePartialTargetDoesNotAffectPlainCreate(t *testing.T) {
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newCleanupCreator(ctrl, symmetrixID)
	pendingPartialTargets.add(creator.partialTargetKey("csi--plain-vol"), partialTargetDevID)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(successCreateResponse("001A6"), nil)

	resp, err := creator.Create(context.Background(), &csi.CreateVolumeRequest{
		Name:          "plain-vol",
		CapacityRange: &csi.CapacityRange{RequiredBytes: 1073741824},
		Parameters:    map[string]string{StoragePoolParam: "SRP_1", ServiceLevelParam: "Optimized"},
	})

	assert.NoError(t, err)
	assert.Contains(t, resp.Volume.VolumeId, "001A6")
	assert.Empty(t, deps.calls)
}

func TestStalePartialTargetsRegistry(t *testing.T) {
	var registry stalePartialTargets

	_, ok := registry.get("a")
	assert.False(t, ok)
	registry.remove("a")

	registry.add("a", "001A4")
	registry.add("b", "001A5")
	got, ok := registry.get("a")
	assert.True(t, ok)
	assert.Equal(t, "001A4", got)

	registry.remove("a")
	_, ok = registry.get("a")
	assert.False(t, ok)
	_, ok = registry.get("b")
	assert.True(t, ok)
}

func TestStalePartialTargetsRegistryIsSafeForConcurrentUse(_ *testing.T) {
	var registry stalePartialTargets
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("key-%d", i%5)
			registry.add(key, "001A4")
			registry.get(key)
			registry.remove(key)
		}(i)
	}
	wg.Wait()
}

// ---------------------------------------------------------------------------
// Snapshot copy verification on success responses (defect #1093)
// ---------------------------------------------------------------------------

func copiedSuccessResponse(devID string) *types.CreateVolumesResponse {
	resp := successCreateResponse(devID)
	resp.Results.Result[0].Steps = []types.ResponseStep{
		{Status: "success", Description: "Create [1] volume, add volume to storage group, and set identifier"},
		{Status: "success", Description: "Copy Data from snapshot [111775356673](00143)", Result: "Data from snapshot copied to [" + devID + "]"},
	}
	return resp
}

func newVerifyingCreator(ctrl *gomock.Controller, symmetrixID string, errs ...error) (*u4p104VolumeCreator, *mocks.MockPmaxClient, *cleanupDeps) {
	creator, mc, deps := newCleanupCreator(ctrl, symmetrixID, errs...)
	creator.apiVersion = copyStepVerifiedAPIVersion
	return creator, mc, deps
}

func TestU4P104VolumeCreator_RetryWithoutCopyStepIsRemovedAndRecreated(t *testing.T) {
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newVerifyingCreator(ctrl, symmetrixID)
	req := snapshotCreateRequest(symmetrixID, "00SRC", "mysnap")

	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil).Times(3)
	gomock.InOrder(
		// The first attempt ends without a usable response (for example a timeout).
		mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(nil, errors.New("context deadline exceeded")),
		// The retry is answered with a success that carries no steps: the blank device.
		mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(successCreateResponse(partialTargetDevID), nil),
		// After the blank device is removed, the next retry is created and copied.
		mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(copiedSuccessResponse("001A5"), nil),
	)

	resp, err := creator.Create(context.Background(), req)
	assert.Nil(t, resp)
	assert.Equal(t, codes.Internal, status.Code(err))

	resp, err = creator.Create(context.Background(), req)
	assert.Nil(t, resp, "a step-less success for a snapshot source must not become CSI success")
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Contains(t, err.Error(), "could not be confirmed")
	assert.Equal(t, []string{symmetrixID + "/" + partialTargetDevID + "/csi--retry-vol"}, deps.calls)

	resp, err = creator.Create(context.Background(), req)
	assert.NoError(t, err)
	assert.Contains(t, resp.Volume.VolumeId, "001A5")
	assert.Len(t, deps.calls, 1)
}

func TestU4P104VolumeCreator_CopiedSnapshotIsAccepted(t *testing.T) {
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newVerifyingCreator(ctrl, symmetrixID)
	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(copiedSuccessResponse("001A5"), nil)

	resp, err := creator.Create(context.Background(), snapshotCreateRequest(symmetrixID, "00SRC", "mysnap"))

	assert.NoError(t, err)
	assert.Contains(t, resp.Volume.VolumeId, "001A5")
	assert.Empty(t, deps.calls)
}

func TestU4P104VolumeCreator_MissingCopyStepNotEnforcedBelowVerifiedAPIVersion(t *testing.T) {
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newCleanupCreator(ctrl, symmetrixID)
	creator.apiVersion = copyStepVerifiedAPIVersion - 1
	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(successCreateResponse("001A5"), nil)

	resp, err := creator.Create(context.Background(), snapshotCreateRequest(symmetrixID, "00SRC", "mysnap"))

	assert.NoError(t, err)
	assert.Contains(t, resp.Volume.VolumeId, "001A5")
	assert.Empty(t, deps.calls)
}

func TestU4P104VolumeCreator_PlainCreateNeedsNoCopyStep(t *testing.T) {
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newVerifyingCreator(ctrl, symmetrixID)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(successCreateResponse("001A6"), nil)

	resp, err := creator.Create(context.Background(), &csi.CreateVolumeRequest{
		Name:          "plain-vol",
		CapacityRange: &csi.CapacityRange{RequiredBytes: 1073741824},
		Parameters:    map[string]string{StoragePoolParam: "SRP_1", ServiceLevelParam: "Optimized"},
	})

	assert.NoError(t, err)
	assert.Contains(t, resp.Volume.VolumeId, "001A6")
	assert.Empty(t, deps.calls)
}

func TestU4P104VolumeCreator_UnverifiedTargetInUseIsAccepted(t *testing.T) {
	fastCleanupRetries(t)
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newVerifyingCreator(ctrl, symmetrixID, status.Error(codes.FailedPrecondition, "Volume is in use"))
	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(successCreateResponse(partialTargetDevID), nil)

	resp, err := creator.Create(context.Background(), snapshotCreateRequest(symmetrixID, "00SRC", "mysnap"))

	assert.NoError(t, err, "a volume already handed to a workload must keep CreateVolume idempotent")
	assert.Contains(t, resp.Volume.VolumeId, partialTargetDevID)
	assert.Len(t, deps.calls, 1, "an in-use volume must not be retried")
	_, recorded := pendingPartialTargets.get(creator.partialTargetKey("csi--retry-vol"))
	assert.False(t, recorded)
}

func TestU4P104VolumeCreator_UnverifiedTargetRemovalFailureIsRecorded(t *testing.T) {
	fastCleanupRetries(t)
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newVerifyingCreator(ctrl, symmetrixID, errors.New("array busy"))
	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(successCreateResponse(partialTargetDevID), nil)

	resp, err := creator.Create(context.Background(), snapshotCreateRequest(symmetrixID, "00SRC", "mysnap"))

	assert.Nil(t, resp)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Contains(t, err.Error(), "could not be removed: array busy")
	assert.Len(t, deps.calls, partialTargetCleanupAttempts)
	recorded, ok := pendingPartialTargets.get(creator.partialTargetKey("csi--retry-vol"))
	assert.True(t, ok)
	assert.Equal(t, partialTargetDevID, recorded)
}

func idempotentSnapshotResponse() *types.CreateVolumesResponse {
	return &types.CreateVolumesResponse{
		Summary: types.ResponseSummary{Total: 1, Succeeded: 1},
		Results: types.CreateVolumesResults{Result: []types.CreateVolumeResponseItem{{
			Status:       "success",
			StorageGroup: &types.StorageGroupRefResponse{ID: "csi--Optimized-SRP_1-SG"},
		}}},
	}
}

func existingVolumeLookup() *types.Volumev1 {
	return &types.Volumev1{Volumes: []types.VolumeEnhanced{{ID: partialTargetDevID, Identifier: "csi--retry-vol", CapCyl: 547}}}
}

func TestU4P104VolumeCreator_ExistingSnapshotTargetWithoutCopyStepIsRemoved(t *testing.T) {
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newVerifyingCreator(ctrl, symmetrixID)
	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(idempotentSnapshotResponse(), nil)
	mc.EXPECT().GetVolumesByIdentifier(gomock.Any(), symmetrixID, gomock.Any()).Return(existingVolumeLookup(), nil)

	resp, err := creator.Create(context.Background(), snapshotCreateRequest(symmetrixID, "00SRC", "mysnap"))

	assert.Nil(t, resp)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Equal(t, []string{symmetrixID + "/" + partialTargetDevID + "/csi--retry-vol"}, deps.calls)
}

func TestU4P104VolumeCreator_ExistingSnapshotTargetInUseIsAccepted(t *testing.T) {
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newVerifyingCreator(ctrl, symmetrixID, status.Error(codes.FailedPrecondition, "Volume is in use"))
	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(idempotentSnapshotResponse(), nil)
	mc.EXPECT().GetVolumesByIdentifier(gomock.Any(), symmetrixID, gomock.Any()).Return(existingVolumeLookup(), nil)

	resp, err := creator.Create(context.Background(), snapshotCreateRequest(symmetrixID, "00SRC", "mysnap"))

	assert.NoError(t, err)
	assert.Contains(t, resp.Volume.VolumeId, partialTargetDevID)
	assert.Len(t, deps.calls, 1)
}

func TestU4P104VolumeCreator_ExistingSnapshotTargetLookupErrorIsReturned(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newVerifyingCreator(ctrl, symmetrixID)
	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(idempotentSnapshotResponse(), nil)
	mc.EXPECT().GetVolumesByIdentifier(gomock.Any(), symmetrixID, gomock.Any()).Return(nil, errors.New("lookup failed"))

	resp, err := creator.Create(context.Background(), snapshotCreateRequest(symmetrixID, "00SRC", "mysnap"))

	assert.Nil(t, resp)
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Empty(t, deps.calls)
}

func TestNeedsCopyVerification(t *testing.T) {
	snapshot := &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: "s"}}}
	volume := &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Volume{Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: "v"}}}
	noSteps := types.CreateVolumeResponseItem{Status: "success"}
	copied := types.CreateVolumeResponseItem{Status: "success", Steps: []types.ResponseStep{{Status: "success", Description: "Copy Data from snapshot"}}}
	copyFailed := types.CreateVolumeResponseItem{Status: "success", Steps: []types.ResponseStep{{Status: "failed", Description: "Copy Data from snapshot"}}}

	tests := []struct {
		name       string
		apiVersion int
		result     types.CreateVolumeResponseItem
		source     *csi.VolumeContentSource
		want       bool
	}{
		{name: "snapshot without copy step", apiVersion: copyStepVerifiedAPIVersion, result: noSteps, source: snapshot, want: true},
		{name: "snapshot with failed copy step", apiVersion: copyStepVerifiedAPIVersion, result: copyFailed, source: snapshot, want: true},
		{name: "snapshot with successful copy step", apiVersion: copyStepVerifiedAPIVersion, result: copied, source: snapshot},
		{name: "newer API version is enforced", apiVersion: copyStepVerifiedAPIVersion + 5, result: noSteps, source: snapshot, want: true},
		{name: "older API version is not enforced", apiVersion: copyStepVerifiedAPIVersion - 1, result: noSteps, source: snapshot},
		{name: "unknown API version is not enforced", result: noSteps, source: snapshot},
		{name: "clone source is only logged", apiVersion: copyStepVerifiedAPIVersion, result: noSteps, source: volume},
		{name: "no content source", apiVersion: copyStepVerifiedAPIVersion, result: noSteps},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			creator := &u4p104VolumeCreator{apiVersion: tc.apiVersion}
			assert.Equal(t, tc.want, creator.needsCopyVerification(context.Background(), tc.result, tc.source))
		})
	}
}
