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
	"path"
	"testing"

	"github.com/dell/csi-powermax/v2/k8sutils"
	"github.com/dell/csi-powermax/v2/pkg/symmetrix/mocks"
	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
)

const (
	adoptSymID   = "000120001965"
	adoptDevID   = "00A3F"
	adoptPrefix  = "CSM"
	adoptSrcSG   = "esxi-rdm-SG"
	adoptVolName = "pvc-import"
	adoptNS      = "mtv-system"
)

func importSourceDevice(identifier string, sgs ...string) *types.Volume {
	return &types.Volume{VolumeID: adoptDevID, VolumeIdentifier: identifier, CapacityCYL: 546, StorageGroupIDList: sgs}
}

func importSourceHeader() *types.VolumeResultPrivate {
	return &types.VolumeResultPrivate{VolumeHeader: types.VolumeHeader{FBA: true, NumSymDevMaskingViews: 1}}
}

func importTestService(t *testing.T) (*service, *record.FakeRecorder) {
	t.Helper()
	s := newTestService(adoptPrefix)
	rec := record.NewFakeRecorder(20)
	s.importRecorderOnce.Do(func() {})
	s.importRecorder = rec
	return s, rec
}

func importTestParams() map[string]string {
	return map[string]string{
		SymmetrixIDParam:               adoptSymID,
		StoragePoolParam:               "SRP_1",
		ServiceLevelParam:              "Optimized",
		CSIPersistentVolumeClaimName:   "import-pvc-001",
		CSIPVCNamespace:                adoptNS,
		importEnabledParam:             "true",
		importAllowedNamespacesParam:   adoptNS,
		importSourceStorageGroupsParam: adoptSrcSG,
	}
}

func importTestRequest(requiredBytes int64) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name:          adoptVolName,
		CapacityRange: &csi.CapacityRange{RequiredBytes: requiredBytes},
		Parameters:    importTestParams(),
	}
}

func drainImportEvents(rec *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func expectSource(c *mocks.MockPmaxClient, vol *types.Volume, hdr *types.VolumeResultPrivate) {
	c.EXPECT().GetVolumeByID(gomock.Any(), adoptSymID, adoptDevID).Return(vol, nil)
	if hdr != nil {
		c.EXPECT().GetPrivVolumeByID(gomock.Any(), adoptSymID, adoptDevID).Return(hdr, nil)
	}
}

func TestImportAsCloneBuildsCloneRequest(t *testing.T) {
	imp := importRequest{SymID: adoptSymID, DevID: adoptDevID}
	tests := []struct {
		name          string
		requestBytes  int64
		limitBytes    int64
		wantBytes     int64
		wantErrorCode codes.Code
	}{
		{name: "request equals source", requestBytes: 546 * cylinderSizeInBytes, wantBytes: 546 * cylinderSizeInBytes},
		{name: "source larger than request is used", requestBytes: 500 * cylinderSizeInBytes, wantBytes: 546 * cylinderSizeInBytes},
		{name: "request larger than source is kept", requestBytes: 600 * cylinderSizeInBytes, wantBytes: 600 * cylinderSizeInBytes},
		{name: "source over the limit rejected", requestBytes: 500 * cylinderSizeInBytes, limitBytes: 520 * cylinderSizeInBytes, wantErrorCode: codes.OutOfRange},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := initMockClient(t, adoptSymID)
			defer cleanMockClients(adoptSymID)
			expectSource(c, importSourceDevice("vm-prod-disk", adoptSrcSG), importSourceHeader())
			s, rec := importTestService(t)
			req := importTestRequest(tc.requestBytes)
			req.CapacityRange.LimitBytes = tc.limitBytes
			out, err := s.importAsClone(context.Background(), req, imp, req.Parameters, c)
			if tc.wantErrorCode != codes.OK {
				assert.Equal(t, tc.wantErrorCode, status.Code(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantBytes, out.GetCapacityRange().GetRequiredBytes())
			assert.Equal(t, adoptVolName, out.GetName())
			assert.Equal(t, req.GetParameters(), out.GetParameters())
			srcID := out.GetVolumeContentSource().GetVolume().GetVolumeId()
			_, symID, devID, _, _, perr := s.parseCsiID(srcID)
			require.NoError(t, perr)
			assert.Equal(t, adoptSymID, symID)
			assert.Equal(t, adoptDevID, devID)
			assert.Nil(t, req.GetVolumeContentSource(), "the original request must not be modified")
			events := drainImportEvents(rec)
			require.Len(t, events, 1)
			assert.Contains(t, events[0], "VolumeImportStarted")
		})
	}
}

func TestImportAsCloneRejections(t *testing.T) {
	imp := importRequest{SymID: adoptSymID, DevID: adoptDevID}
	tests := []struct {
		name     string
		setup    func(c *mocks.MockPmaxClient)
		mutate   func(*csi.CreateVolumeRequest)
		wantCode codes.Code
		wantMsg  string
	}{
		{name: "content source already set", setup: func(_ *mocks.MockPmaxClient) {},
			mutate: func(r *csi.CreateVolumeRequest) {
				r.VolumeContentSource = &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Volume{Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: "x"}}}
			}, wantCode: codes.InvalidArgument, wantMsg: "dataSource"},
		{name: "device not found", setup: func(c *mocks.MockPmaxClient) {
			c.EXPECT().GetVolumeByID(gomock.Any(), adoptSymID, adoptDevID).Return(nil, errors.New("cannot be found"))
		}, wantCode: codes.FailedPrecondition, wantMsg: "not found on Symmetrix"},
		{name: "array read fails for a reason other than not found", setup: func(c *mocks.MockPmaxClient) {
			c.EXPECT().GetVolumeByID(gomock.Any(), adoptSymID, adoptDevID).Return(nil, errors.New("connection timed out"))
		}, wantCode: codes.Unavailable, wantMsg: "could not read device"},
		{name: "device outside approved storage group", setup: func(c *mocks.MockPmaxClient) {
			expectSource(c, importSourceDevice("vm-prod-disk", "prod-SG"), nil)
		}, wantCode: codes.PermissionDenied, wantMsg: "approved import source Storage Group"},
		{name: "private lookup fails", setup: func(c *mocks.MockPmaxClient) {
			c.EXPECT().GetVolumeByID(gomock.Any(), adoptSymID, adoptDevID).Return(importSourceDevice("vm-prod-disk", adoptSrcSG), nil)
			c.EXPECT().GetPrivVolumeByID(gomock.Any(), adoptSymID, adoptDevID).Return(nil, errors.New("boom"))
		}, wantCode: codes.Internal, wantMsg: "could not read device"},
		{name: "ineligible device", setup: func(c *mocks.MockPmaxClient) {
			hdr := importSourceHeader()
			hdr.VolumeHeader.VVol = true
			expectSource(c, importSourceDevice("vm-prod-disk", adoptSrcSG), hdr)
		}, wantCode: codes.FailedPrecondition, wantMsg: "VVol"},
		{name: "already csi managed", setup: func(c *mocks.MockPmaxClient) {
			expectSource(c, importSourceDevice("csi-CSM-other-pvc", adoptSrcSG), importSourceHeader())
		}, wantCode: codes.FailedPrecondition, wantMsg: "already managed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := initMockClient(t, adoptSymID)
			defer cleanMockClients(adoptSymID)
			tc.setup(c)
			s, _ := importTestService(t)
			req := importTestRequest(546 * cylinderSizeInBytes)
			if tc.mutate != nil {
				tc.mutate(req)
			}
			out, err := s.importAsClone(context.Background(), req, imp, req.Parameters, c)
			assert.Nil(t, out)
			assert.Equal(t, tc.wantCode, status.Code(err))
			assert.Contains(t, err.Error(), tc.wantMsg)
		})
	}
}

// A replicated StorageClass is rejected before the array is read: the strict mock fails on any call.
func TestImportAsCloneRejectsReplicatedStorageClass(t *testing.T) {
	c := initMockClient(t, adoptSymID)
	defer cleanMockClients(adoptSymID)
	s, _ := importTestService(t)
	req := importTestRequest(546 * cylinderSizeInBytes)
	req.Parameters[path.Join(s.getReplicationPrefix(), RepEnabledParam)] = "true"
	_, err := s.importAsClone(context.Background(), req, importRequest{SymID: adoptSymID, DevID: adoptDevID}, req.Parameters, c)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Contains(t, err.Error(), "replicated")
}

func TestImportAsCloneSourceStorageGroupIsBootLUN(t *testing.T) {
	c := initMockClient(t, adoptSymID)
	defer cleanMockClients(adoptSymID)
	expectSource(c, importSourceDevice("vm-prod-disk", adoptSrcSG), nil)
	s, _ := importTestService(t)
	s.adoptedHosts = map[string]adoptedHostInfo{adoptSymID: {HostID: "bfs-host", BootLUNs: []bootLUNInfo{{StorageGroupID: adoptSrcSG}}}}
	req := importTestRequest(546 * cylinderSizeInBytes)
	_, err := s.importAsClone(context.Background(), req, importRequest{SymID: adoptSymID, DevID: adoptDevID}, req.Parameters, c)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "boot-LUN")
}

func TestImportEventFor(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		reason string
	}{
		{name: "array read failure is a failure", err: importCloneError{status.Error(codes.Unavailable, "timed out")}, reason: "VolumeImportFailed"},
		{name: "clone failure is a failure", err: importCloneError{status.Error(codes.ResourceExhausted, "SRP full")}, reason: "VolumeImportFailed"},
		{name: "wrapped clone failure is a failure", err: fmt.Errorf("outer: %w", importCloneError{status.Error(codes.Internal, "boom")}), reason: "VolumeImportFailed"},
		{name: "device not found is a failure", err: importCloneError{status.Error(codes.FailedPrecondition, "device 'X' not found on Symmetrix 'Y'")}, reason: "VolumeImportFailed"},
		{name: "validation failure", err: status.Error(codes.FailedPrecondition, "is a VVol device"), reason: "VolumeImportValidationFailed"},
		{name: "authorization failure", err: status.Error(codes.PermissionDenied, "not permitted"), reason: "VolumeImportValidationFailed"},
		{name: "unwrapped internal error is validation", err: status.Error(codes.Internal, "array busy"), reason: "VolumeImportValidationFailed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eventType, reason := importEventFor(tc.err)
			assert.Equal(t, "Warning", eventType)
			assert.Equal(t, tc.reason, reason)
		})
	}
}

func TestEmitImportResult(t *testing.T) {
	params := importTestParams()
	t.Run("not an import posts nothing", func(t *testing.T) {
		s, rec := importTestService(t)
		s.emitImportResult(nil, params, adoptSymID, errors.New("x"))
		assert.Empty(t, drainImportEvents(rec))
	})
	t.Run("success", func(t *testing.T) {
		s, rec := importTestService(t)
		s.emitImportResult(&importRequest{SymID: adoptSymID, DevID: adoptDevID}, params, adoptSymID, nil)
		events := drainImportEvents(rec)
		require.Len(t, events, 1)
		assert.Contains(t, events[0], "VolumeImportSucceeded")
		assert.Contains(t, events[0], "source device is unchanged")
	})
	t.Run("failure", func(t *testing.T) {
		s, rec := importTestService(t)
		s.emitImportResult(&importRequest{SymID: adoptSymID, DevID: adoptDevID}, params, adoptSymID, importCloneError{status.Error(codes.Internal, "clone failed")})
		events := drainImportEvents(rec)
		require.Len(t, events, 1)
		assert.Contains(t, events[0], "Warning VolumeImportFailed")
	})
}

func TestEmitImportEventWithoutRecorderIsNoOp(t *testing.T) {
	s := newTestService(adoptPrefix)
	assert.NotPanics(t, func() {
		s.emitImportEvent("import-pvc-001", adoptNS, "Normal", "VolumeImportStarted", "started")
	})
}

func TestNewImportRecorder(t *testing.T) {
	assert.Nil(t, newImportRecorder(nil))
	assert.NotNil(t, newImportRecorder(fake.NewSimpleClientset()))
}

func TestCreateVolumeImportRejectionNeverProvisions(t *testing.T) {
	c := initMockClient(t, adoptSymID)
	defer cleanMockClients(adoptSymID)
	_ = c
	s, rec := importTestService(t)
	s.k8sUtils = &k8sutils.K8sUtils{KubernetesClient: &k8sutils.KubernetesClient{ClientSet: fake.NewSimpleClientset(&corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "import-pvc-001", Namespace: adoptNS, Annotations: map[string]string{importVolumeNameAnnotation: adoptSymID + "/" + adoptDevID}},
	})}}
	req := importTestRequest(546 * cylinderSizeInBytes)
	req.Parameters[importEnabledParam] = "false"
	_, err := s.CreateVolume(context.Background(), req)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	events := drainImportEvents(rec)
	require.Len(t, events, 1)
	assert.Contains(t, events[0], "VolumeImportValidationFailed")
}

// The rewritten request must drive the unchanged 10.4 creator into a CopyFrom clone of the source device.
func TestImportedRequestClonesSourceDeviceThrough104Creator(t *testing.T) {
	c := initMockClient(t, adoptSymID)
	defer cleanMockClients(adoptSymID)
	expectSource(c, importSourceDevice("vm-prod-disk", adoptSrcSG), importSourceHeader())
	s, _ := importTestService(t)
	req := importTestRequest(546 * cylinderSizeInBytes)
	cloneReq, err := s.importAsClone(context.Background(), req, importRequest{SymID: adoptSymID, DevID: adoptDevID}, req.Parameters, c)
	require.NoError(t, err)

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mc := mocks.NewMockPmaxClient(ctrl)
	mc.EXPECT().CreateVolume(gomock.Any(), adoptSymID, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, r types.CreateVolumesRequest, _ ...http.Header) (*types.CreateVolumesResponse, error) {
			local := r.Volumes[0].Actions.ManageReplication.Local
			assert.Equal(t, "CopyFrom", local.Action)
			assert.Equal(t, adoptDevID, local.Volume.ID)
			require.NotNil(t, local.EstablishTerminate)
			assert.True(t, *local.EstablishTerminate)
			assert.Equal(t, float64(546), r.Volumes[0].CreateNew.CreateNewFromAttributes.VolumeSize)
			assert.Nil(t, r.Volumes[0].Actions.ManageIdentifier, "the source device must not be renamed")
			return &types.CreateVolumesResponse{
				Summary: types.ResponseSummary{Total: 1, Succeeded: 1},
				Results: types.CreateVolumesResults{Result: []types.CreateVolumeResponseItem{{
					Status: "success",
					Volume: &types.VolumeRefResponse{ID: "00B10", Identifier: "csi-CSM-clone"},
				}}},
			}, nil
		}).Times(1)
	creator := &u4p104VolumeCreator{
		s:             &snapshotDeps{service: &service{}},
		pmaxClient:    mc,
		pmaxClient104: mc,
		symmetrixID:   adoptSymID,
		params:        cloneReq.GetParameters(),
	}
	resp, err := creator.Create(context.Background(), cloneReq)
	require.NoError(t, err)
	assert.Equal(t, "csi-CSM-clone-"+adoptSymID+"-00B10", resp.GetVolume().GetVolumeId())
}

// Task 1.7: deleting an imported clone only touches the clone device. The strict mock fails on any call that uses the source device.
func TestDeleteVolumeOfImportedCloneNeverTouchesSource(t *testing.T) {
	c := initMockClient(t, adoptSymID)
	t.Cleanup(func() { cleanMockClients(adoptSymID) })
	s, _ := importTestService(t)
	const cloneDevID = "00B10"
	volName := "csi-CSM-" + adoptVolName
	cloneID := volName + "-" + adoptSymID + "-" + cloneDevID
	c.EXPECT().GetVersionDetails(gomock.Any()).AnyTimes().Return(&types.VersionDetails{Version: importVersion104, APIVersion: "104"}, nil)
	c.EXPECT().GetVolumeByID(gomock.Any(), adoptSymID, cloneDevID).AnyTimes().Return(&types.Volume{VolumeID: cloneDevID, VolumeIdentifier: volName, CapacityCYL: 546}, nil)
	c.EXPECT().RenameVolume(gomock.Any(), adoptSymID, cloneDevID, gomock.Any()).Times(1).Return(&types.Volume{VolumeID: cloneDevID}, nil)
	s.deletionWorker = &deletionWorker{DeletionRequestChan: make(chan deletionRequest, 1)}
	queued := make(chan deletionRequest, 1)
	go func() {
		r := <-s.deletionWorker.DeletionRequestChan
		queued <- r
		r.errChan <- nil
	}()

	_, err := s.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: cloneID})
	require.NoError(t, err)
	got := <-queued
	assert.Equal(t, cloneDevID, got.DeviceID)
	assert.Equal(t, adoptSymID, got.SymID)
}
