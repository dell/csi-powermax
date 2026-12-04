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
	"testing"
	"time"

	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Incomplete copy step on a success response, and cancellation of the cleanup retries (defect #1093).

const incompleteCopyIdentifier = "csi--retry-vol"

func incompleteCopyResponse(devID string) *types.CreateVolumesResponse {
	resp := successCreateResponse(devID)
	resp.Results.Result[0].Steps = []types.ResponseStep{
		{Status: "success", Description: "Create [1] volume, add volume to storage group, and set identifier"},
		{Status: "in_progress", Description: "Copy Data from snapshot [111775356673](00143)", Result: "pending"},
	}
	return resp
}

func TestU4P104VolumeCreator_IncompleteCopyIsRemovedAndRecreated(t *testing.T) {
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	// The REST API version is below the one that enforces a missing copy step, so only
	// the removal of the incomplete target protects the retry.
	creator, mc, deps := newCleanupCreator(ctrl, symmetrixID)
	req := snapshotCreateRequest(symmetrixID, "00SRC", "mysnap")

	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil).Times(2)
	gomock.InOrder(
		mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(incompleteCopyResponse(partialTargetDevID), nil),
		mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(copiedSuccessResponse("001A5"), nil),
	)

	resp, err := creator.Create(context.Background(), req)
	assert.Nil(t, resp)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Contains(t, err.Error(), "content copy is incomplete")
	assert.Contains(t, err.Error(), "unpopulated device "+partialTargetDevID+" was removed")
	assert.Equal(t, []string{symmetrixID + "/" + partialTargetDevID + "/" + incompleteCopyIdentifier}, deps.calls)

	resp, err = creator.Create(context.Background(), req)
	assert.NoError(t, err)
	assert.Contains(t, resp.Volume.VolumeId, "001A5")
	assert.Len(t, deps.calls, 1)
}

func TestU4P104VolumeCreator_IncompleteCopyCleanupFailureBlocksRetry(t *testing.T) {
	fastCleanupRetries(t)
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newCleanupCreator(ctrl, symmetrixID, errors.New("array busy"))
	req := snapshotCreateRequest(symmetrixID, "00SRC", "mysnap")

	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil).Times(2)
	// Only one CreateVolume is allowed: the retry must not reach the array while the
	// incomplete target is still present.
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(incompleteCopyResponse(partialTargetDevID), nil).Times(1)

	resp, err := creator.Create(context.Background(), req)
	assert.Nil(t, resp)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Contains(t, err.Error(), "content copy is incomplete")
	assert.Contains(t, err.Error(), "could not be removed: array busy")
	assert.Len(t, deps.calls, partialTargetCleanupAttempts)
	recorded, ok := pendingPartialTargets.get(creator.partialTargetKey(incompleteCopyIdentifier))
	assert.True(t, ok, "the incomplete target must be remembered")
	assert.Equal(t, partialTargetDevID, recorded)

	resp, err = creator.Create(context.Background(), req)
	assert.Nil(t, resp)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Contains(t, err.Error(), "still awaiting removal")
}

func TestU4P104VolumeCreator_IncompleteCopyInUseTargetIsNotRecorded(t *testing.T) {
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newCleanupCreator(ctrl, symmetrixID, status.Error(codes.FailedPrecondition, "in use"))
	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(incompleteCopyResponse(partialTargetDevID), nil)

	resp, err := creator.Create(context.Background(), snapshotCreateRequest(symmetrixID, "00SRC", "mysnap"))

	assert.Nil(t, resp)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Contains(t, err.Error(), "content copy is incomplete")
	assert.NotContains(t, err.Error(), "was removed")
	assert.Len(t, deps.calls, 1, "an in-use target is not retried")
	_, ok := pendingPartialTargets.get(creator.partialTargetKey(incompleteCopyIdentifier))
	assert.False(t, ok, "an in-use target must not be recorded for removal")
}

func TestRemovePartialTarget_StopsWhenContextIsCancelled(t *testing.T) {
	oldDelay := partialTargetCleanupDelay
	partialTargetCleanupDelay = time.Hour
	t.Cleanup(func() { partialTargetCleanupDelay = oldDelay })

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	creator, _, deps := newCleanupCreator(ctrl, "000197900049", errors.New("array busy"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan error, 1)
	go func() { done <- creator.removePartialTarget(ctx, incompleteCopyIdentifier, partialTargetDevID) }()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
		assert.Contains(t, err.Error(), "array busy")
		assert.Len(t, deps.calls, 1, "no further attempt is made once the context is cancelled")
	case <-time.After(5 * time.Second):
		t.Fatal("removePartialTarget did not return after its context was cancelled")
	}
}

func TestRemovePartialTarget_ContextDeadlineDuringWait(t *testing.T) {
	oldDelay := partialTargetCleanupDelay
	partialTargetCleanupDelay = time.Hour
	t.Cleanup(func() { partialTargetCleanupDelay = oldDelay })

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	creator, _, deps := newCleanupCreator(ctrl, "000197900049", errors.New("array busy"))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := creator.removePartialTarget(ctx, incompleteCopyIdentifier, partialTargetDevID)

	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Len(t, deps.calls, 1)
}
