/*
 *
 * Copyright © 2026 Dell Inc. or its subsidiaries. All Rights Reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *   http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 */

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/dell/csi-powermax/v2/pkg/symmetrix/mocks"
	pmax "github.com/dell/gopowermax/v2"
	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func notFoundErr() error {
	return &types.Error{Message: "Could not find resource for full path", HTTPStatusCode: http.StatusNotFound}
}

func TestIsRouteNotFoundError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", errors.New("boom"), false},
		{"gopowermax 404", notFoundErr(), true},
		{"wrapped gopowermax 404", fmt.Errorf("ctx: %w", notFoundErr()), true},
		{"gopowermax 400", &types.Error{HTTPStatusCode: http.StatusBadRequest}, false},
		{"gopowermax 409", &types.Error{HTTPStatusCode: http.StatusConflict}, false},
		{"gopowermax 500", &types.Error{HTTPStatusCode: http.StatusInternalServerError}, false},
		{"grpc NotFound status is not a route-missing error", status.Error(codes.NotFound, "volume not found"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isRouteNotFoundError(tt.err))
		})
	}
}

func TestIsVersionMismatchError(t *testing.T) {
	marked := newVersionMismatchError(status.Error(codes.Internal, "x"), notFoundErr())
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", errors.New("boom"), false},
		{"bare gopowermax 404 is not a marker", notFoundErr(), false},
		{"wrapped gopowermax 404 is not a marker", fmt.Errorf("ctx: %w", notFoundErr()), false},
		{"grpc NotFound status", status.Error(codes.NotFound, "volume not found"), false},
		{"versionMismatchError", marked, true},
		{"wrapped versionMismatchError", fmt.Errorf("ctx: %w", marked), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isVersionMismatchError(tt.err))
		})
	}
}

func TestVersionMismatchError_PreservesGRPCStatus(t *testing.T) {
	wrapped := status.Error(codes.Internal, "Failed to create volume: Could not find resource")
	err := newVersionMismatchError(wrapped, notFoundErr())
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Equal(t, wrapped.Error(), err.Error())
	var apiErr *types.Error
	assert.True(t, errors.As(err, &apiErr))
}

func newU4P104CreatorForTest(client pmax.Pmax) *u4p104VolumeCreator {
	return &u4p104VolumeCreator{
		s:             &service{},
		pmaxClient:    client,
		pmaxClient104: client,
		symmetrixID:   testSymIDA,
		params:        map[string]string{StoragePoolParam: "SRP_1", ServiceLevelParam: "Optimized"},
	}
}

func createVolumeReqForTest() *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name: "test-volume",
		CapacityRange: &csi.CapacityRange{
			RequiredBytes: 1073741824,
		},
		Parameters: map[string]string{StoragePoolParam: "SRP_1", ServiceLevelParam: "Optimized"},
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		}},
	}
}

func TestU4P104VolumeCreator_PrivateV1NotFound_ReturnsVersionMismatch(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := mocks.NewMockPmaxClient(ctrl)
	client.EXPECT().CreateVolume(gomock.Any(), testSymIDA, gomock.Any(), gomock.Any()).Return(nil, notFoundErr()).Times(1)

	_, err := newU4P104CreatorForTest(client).Create(context.Background(), createVolumeReqForTest())
	require.Error(t, err)
	assert.True(t, isVersionMismatchError(err))
	assert.Equal(t, codes.Internal, status.Code(err), "gRPC code is unchanged when the mismatch is not handled")
}

func TestU4P104VolumeCreator_OtherAPIError_IsNotVersionMismatch(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := mocks.NewMockPmaxClient(ctrl)
	client.EXPECT().CreateVolume(gomock.Any(), testSymIDA, gomock.Any(), gomock.Any()).
		Return(nil, &types.Error{Message: "server error", HTTPStatusCode: http.StatusInternalServerError}).Times(1)

	_, err := newU4P104CreatorForTest(client).Create(context.Background(), createVolumeReqForTest())
	require.Error(t, err)
	assert.False(t, isVersionMismatchError(err))
}

// newU4P104PublisherForTest prepares mocks so that Publish reaches PublishMaskingViews.
func newU4P104PublisherForTest(t *testing.T, publishResp *types.PublishMaskingViewResponse, publishErr error) *u4p104VolumePublisher {
	ctrl := gomock.NewController(t)
	legacy := mocks.NewMockPmaxClient(ctrl)
	client104 := mocks.NewMockPmaxClient(ctrl)
	nodeCache.Delete("000120000001:worker-1")
	legacy.EXPECT().GetVolumeByID(gomock.Any(), "000120000001", "011AB").Return(&types.Volume{
		VolumeID: "011AB", VolumeIdentifier: "csi-ABC-pmax-testvol", EffectiveWWN: "60000970000120000001533030314142",
	}, nil).Times(1)
	legacy.EXPECT().GetMaskingViewByID(gomock.Any(), "000120000001", gomock.Any()).Return(nil, errors.New("not found")).AnyTimes()
	legacy.EXPECT().GetHostByID(gomock.Any(), "000120000001", gomock.Any()).
		Return(&types.Host{HostID: "csi-node--worker-1", HostType: "iSCSI"}, nil).AnyTimes()
	client104.EXPECT().PublishMaskingViews(gomock.Any(), "000120000001", gomock.Any()).Return(publishResp, publishErr).Times(1)
	return &u4p104VolumePublisher{
		s:            &service{opts: Opts{PortGroups: []string{"csi-pg-1"}}},
		legacyClient: legacy,
		client104:    client104,
		symID:        "000120000001",
		devID:        "011AB",
		volID:        "csi-ABC-pmax-testvol-000120000001-011AB",
		volumeName:   "csi-ABC-pmax-testvol",
	}
}

func publishReqForTest() *csi.ControllerPublishVolumeRequest {
	return &csi.ControllerPublishVolumeRequest{
		NodeId: "worker-1",
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		},
	}
}

func TestU4P104VolumePublisher_PublishMaskingViewsNotFound_ReturnsVersionMismatch(t *testing.T) {
	p := newU4P104PublisherForTest(t, nil, notFoundErr())
	_, err := p.Publish(context.Background(), publishReqForTest())
	require.Error(t, err)
	assert.True(t, isVersionMismatchError(err))
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Contains(t, err.Error(), "PublishMaskingViews failed")
}

func TestU4P104VolumePublisher_PartialFailure_IsNotVersionMismatch(t *testing.T) {
	resp := &types.PublishMaskingViewResponse{}
	resp.Summary.Total = 1
	resp.Summary.Failed = 1
	p := newU4P104PublisherForTest(t, resp, errors.New("PublishMaskingViews: none succeeded (total=1, failed=1)"))
	_, err := p.Publish(context.Background(), publishReqForTest())
	require.Error(t, err)
	assert.False(t, isVersionMismatchError(err))
	assert.Equal(t, codes.Internal, status.Code(err))
}

// stubCreator records calls and returns a fixed result.
type stubCreator struct {
	path  backendPath
	calls int
	resp  *csi.CreateVolumeResponse
	err   error
}

func (c *stubCreator) Create(_ context.Context, _ *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	c.calls++
	return c.resp, c.err
}

type creatorStubs struct {
	u4p104   *stubCreator
	legacy   *stubCreator
	versions []string
}

func installCreatorStubs(t *testing.T, u4p104Err, legacyErr error) *creatorStubs {
	t.Helper()
	stubs := &creatorStubs{
		u4p104: &stubCreator{path: backendU4P104, err: u4p104Err, resp: &csi.CreateVolumeResponse{Volume: &csi.Volume{VolumeId: "u4p104"}}},
		legacy: &stubCreator{path: backendLegacy, err: legacyErr, resp: &csi.CreateVolumeResponse{Volume: &csi.Volume{VolumeId: "legacy"}}},
	}
	orig := creatorForFunc
	creatorForFunc = func(_ *service, _ pmax.Pmax, _ pmax.Pmax, _, _ string, _ map[string]string, _ bool, version string, _ int, _ []*csi.VolumeCapability, _ *csi.VolumeContentSource) (backendPath, volumeCreator) {
		stubs.versions = append(stubs.versions, version)
		if selectBackendPath(backendSelectionProfile{}, version) == backendU4P104 {
			return backendU4P104, stubs.u4p104
		}
		return backendLegacy, stubs.legacy
	}
	t.Cleanup(func() { creatorForFunc = orig })
	return stubs
}

func newVersionClient(t *testing.T) *mocks.MockPmaxClient {
	t.Helper()
	ctrl := gomock.NewController(t)
	client := mocks.NewMockPmaxClient(ctrl)
	client.EXPECT().GetHTTPClient().Return(&http.Client{}).AnyTimes()
	return client
}

func TestCreateVolumeOnSelectedPath(t *testing.T) {
	ctx := context.Background()
	req := createVolumeReqForTest()

	t.Run("downgrade 404 invalidates, re-fetches and retries once on legacy", func(t *testing.T) {
		stubs := installCreatorStubs(t, newVersionMismatchError(status.Error(codes.Internal, "x"), notFoundErr()), nil)
		client := newVersionClient(t)
		client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.3.0.9", APIVersion: "103"}, nil).Times(1)
		s := &service{}
		s.getVersionCache().versionEntries.Store(symmetrixKey(client, testSymIDA), &types.VersionDetails{Version: "V10.4.0.4", APIVersion: "104"})

		resp, err := s.createVolumeOnSelectedPath(ctx, req, client, testSymIDA, "req-1", nil, false, "V10.4.0.4", 104)
		require.NoError(t, err)
		assert.Equal(t, "legacy", resp.GetVolume().GetVolumeId())
		assert.Equal(t, 1, stubs.u4p104.calls)
		assert.Equal(t, 1, stubs.legacy.calls)
		assert.Equal(t, []string{"V10.4.0.4", "V10.3.0.9"}, stubs.versions)
		cached, ok := s.getVersionCache().versionEntries.Load(symmetrixKey(client, testSymIDA))
		require.True(t, ok)
		assert.Equal(t, "103", cached.(*types.VersionDetails).APIVersion, "cache holds the refreshed version")
	})

	t.Run("cache already refreshed to legacy by another request: no invalidation or re-fetch", func(t *testing.T) {
		stubs := installCreatorStubs(t, newVersionMismatchError(status.Error(codes.Internal, "x"), notFoundErr()), nil)
		client := newVersionClient(t)
		s := &service{}
		s.getVersionCache().versionEntries.Store(symmetrixKey(client, testSymIDA), &types.VersionDetails{Version: "V10.3.0.9", APIVersion: "103"})

		resp, err := s.createVolumeOnSelectedPath(ctx, req, client, testSymIDA, "req-1", nil, false, "V10.4.0.13", 104)
		require.NoError(t, err)
		assert.Equal(t, "legacy", resp.GetVolume().GetVolumeId())
		assert.Equal(t, []string{"V10.4.0.13", "V10.3.0.9"}, stubs.versions)
		assert.Empty(t, s.transitionEpochs, "no transition epoch is consumed")
	})

	t.Run("failover 10.4.0.13 to 10.4.0.2 falls back to legacy", func(t *testing.T) {
		stubs := installCreatorStubs(t, newVersionMismatchError(status.Error(codes.Internal, "x"), notFoundErr()), nil)
		client := newVersionClient(t)
		client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.4.0.2", APIVersion: "104"}, nil).Times(1)
		s := &service{}

		resp, err := s.createVolumeOnSelectedPath(ctx, req, client, testSymIDA, "req-1", nil, false, "V10.4.0.13", 104)
		require.NoError(t, err)
		assert.Equal(t, "legacy", resp.GetVolume().GetVolumeId())
		assert.Equal(t, 1, stubs.legacy.calls)
	})

	t.Run("legacy retry failure is returned without a second retry", func(t *testing.T) {
		legacyErr := status.Error(codes.Internal, "legacy failed")
		stubs := installCreatorStubs(t, newVersionMismatchError(status.Error(codes.Internal, "x"), notFoundErr()), legacyErr)
		client := newVersionClient(t)
		client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.3.0.9", APIVersion: "103"}, nil).Times(1)
		s := &service{}

		_, err := s.createVolumeOnSelectedPath(ctx, req, client, testSymIDA, "req-1", nil, false, "V10.4.0.4", 104)
		assert.Equal(t, legacyErr, err)
		assert.Equal(t, 1, stubs.u4p104.calls)
		assert.Equal(t, 1, stubs.legacy.calls)
	})

	t.Run("re-fetch failure uses the safe baseline", func(t *testing.T) {
		stubs := installCreatorStubs(t, newVersionMismatchError(status.Error(codes.Internal, "x"), notFoundErr()), nil)
		client := newVersionClient(t)
		client.EXPECT().GetVersionDetails(gomock.Any()).Return(nil, errors.New("connection refused")).Times(1)
		s := &service{}

		resp, err := s.createVolumeOnSelectedPath(ctx, req, client, testSymIDA, "req-1", nil, false, "V10.4.0.4", 104)
		require.NoError(t, err)
		assert.Equal(t, "legacy", resp.GetVolume().GetVolumeId())
		assert.Equal(t, []string{"V10.4.0.4", ""}, stubs.versions)
	})

	t.Run("refreshed version still selects 10.4: original error, no retry", func(t *testing.T) {
		mismatch := newVersionMismatchError(status.Error(codes.Internal, "x"), notFoundErr())
		stubs := installCreatorStubs(t, mismatch, nil)
		client := newVersionClient(t)
		client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.4.0.13", APIVersion: "104"}, nil).Times(1)
		s := &service{}

		_, err := s.createVolumeOnSelectedPath(ctx, req, client, testSymIDA, "req-1", nil, false, "V10.4.0.13", 104)
		assert.Equal(t, mismatch, err)
		assert.Equal(t, 1, stubs.u4p104.calls)
		assert.Equal(t, 0, stubs.legacy.calls)
	})

	t.Run("non-mismatch error does not invalidate", func(t *testing.T) {
		otherErr := status.Error(codes.Internal, "timeout")
		stubs := installCreatorStubs(t, otherErr, nil)
		client := newVersionClient(t)
		s := &service{}
		s.getVersionCache().versionEntries.Store(symmetrixKey(client, testSymIDA), &types.VersionDetails{Version: "V10.4.0.4", APIVersion: "104"})

		_, err := s.createVolumeOnSelectedPath(ctx, req, client, testSymIDA, "req-1", nil, false, "V10.4.0.4", 104)
		assert.Equal(t, otherErr, err)
		assert.Equal(t, 0, stubs.legacy.calls)
		_, ok := s.getVersionCache().versionEntries.Load(symmetrixKey(client, testSymIDA))
		assert.True(t, ok, "cache untouched")
	})

	t.Run("legacy path selected up front is used directly", func(t *testing.T) {
		stubs := installCreatorStubs(t, nil, nil)
		client := newVersionClient(t)
		s := &service{}

		resp, err := s.createVolumeOnSelectedPath(ctx, req, client, testSymIDA, "req-1", nil, false, "V10.3.0.9", 103)
		require.NoError(t, err)
		assert.Equal(t, "legacy", resp.GetVolume().GetVolumeId())
		assert.Equal(t, 0, stubs.u4p104.calls)
	})
}

type stubPublisher struct {
	calls int
	resp  *csi.ControllerPublishVolumeResponse
	err   error
}

func (p *stubPublisher) Publish(_ context.Context, _ *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	p.calls++
	return p.resp, p.err
}

type publisherStubs struct {
	u4p104   *stubPublisher
	legacy   *stubPublisher
	versions []string
}

func installPublisherStubs(t *testing.T, u4p104Err, legacyErr error) *publisherStubs {
	t.Helper()
	stubs := &publisherStubs{
		u4p104: &stubPublisher{err: u4p104Err, resp: &csi.ControllerPublishVolumeResponse{PublishContext: map[string]string{"path": "u4p104"}}},
		legacy: &stubPublisher{err: legacyErr, resp: &csi.ControllerPublishVolumeResponse{PublishContext: map[string]string{"path": "legacy"}}},
	}
	orig := publisherForFunc
	publisherForFunc = func(_ context.Context, _ *service, _ pmax.Pmax, _ pmax.Pmax, _, _, _, _, _, _, _ string, version string, _ *csi.VolumeCapability) (backendPath, volumePublisher) {
		stubs.versions = append(stubs.versions, version)
		if selectBackendPath(backendSelectionProfile{}, version) == backendU4P104 {
			return backendU4P104, stubs.u4p104
		}
		return backendLegacy, stubs.legacy
	}
	t.Cleanup(func() { publisherForFunc = orig })
	return stubs
}

func TestPublishOnSelectedPath(t *testing.T) {
	ctx := context.Background()
	req := publishReqForTest()

	t.Run("downgrade 404 invalidates, re-fetches and retries once on legacy", func(t *testing.T) {
		stubs := installPublisherStubs(t, newVersionMismatchError(status.Error(codes.Internal, "x"), notFoundErr()), nil)
		client := newVersionClient(t)
		client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.3.0.9", APIVersion: "103"}, nil).Times(1)
		s := &service{}

		resp, err := s.publishOnSelectedPath(ctx, req, client, testSymIDA, "011AB", "vol", "volName", "", "", "req-1", "V10.4.0.4")
		require.NoError(t, err)
		assert.Equal(t, "legacy", resp.GetPublishContext()["path"])
		assert.Equal(t, 1, stubs.u4p104.calls)
		assert.Equal(t, 1, stubs.legacy.calls)
		assert.Equal(t, []string{"V10.4.0.4", "V10.3.0.9"}, stubs.versions)
	})

	t.Run("non-mismatch error is returned unchanged", func(t *testing.T) {
		otherErr := status.Error(codes.Internal, "10.4 PublishMaskingViews failed for masking view mv")
		stubs := installPublisherStubs(t, otherErr, nil)
		client := newVersionClient(t)
		s := &service{}

		_, err := s.publishOnSelectedPath(ctx, req, client, testSymIDA, "011AB", "vol", "volName", "", "", "req-1", "V10.4.0.4")
		assert.Equal(t, otherErr, err)
		assert.Equal(t, 0, stubs.legacy.calls)
	})

	t.Run("refreshed version still selects 10.4: original error, no retry", func(t *testing.T) {
		mismatch := newVersionMismatchError(status.Error(codes.Internal, "x"), notFoundErr())
		stubs := installPublisherStubs(t, mismatch, nil)
		client := newVersionClient(t)
		client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.4.0.13", APIVersion: "104"}, nil).Times(1)
		s := &service{}

		_, err := s.publishOnSelectedPath(ctx, req, client, testSymIDA, "011AB", "vol", "volName", "", "", "req-1", "V10.4.0.13")
		assert.Equal(t, mismatch, err)
		assert.Equal(t, 0, stubs.legacy.calls)
	})
}

// SelectOrCreateFCPGForHost is not a Tier 1 site: the enhanced port-groups
// endpoint returns 200 on Unisphere 10.3.0.x and 10.4.0.2, so a 404 from it is
// not a version discriminator and must not invalidate the cache.
func TestSelectOrCreateFCPGForHost_NotFoundIsNotTier1Trigger(t *testing.T) {
	const symID = "000120000001"
	client := newVersionClient(t)
	setupFCInitiatorMocks(client, symID)
	client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.4.0.4", APIVersion: "104"}, nil).Times(1)
	client.EXPECT().GetSymmetrixByID(gomock.Any(), symID).Return(&types.Symmetrix{SymmetrixID: symID, Microcode: "6079.325.0"}, nil).Times(1)
	client.EXPECT().GetPortGroupListByType(gomock.Any(), symID, "fibre").Return(nil, notFoundErr()).Times(1)

	s := &service{}
	host := &types.Host{HostID: "host1", HostType: "Fibre", Initiators: []string{"5000000000000001"}}
	_, err := s.SelectOrCreateFCPGForHost(context.Background(), symID, host, client)
	require.Error(t, err)

	_, ok := s.getVersionCache().versionEntries.Load(symmetrixKey(client, symID))
	assert.True(t, ok, "version cache must not be invalidated by a port-groups 404")
}

// Lab-observed Unisphere versions (2026-11-05). V10.4.0.2 reports API 104 but
// does not serve the private v1 routes, so the backend decision must use the
// full version string via minU4PBackendVersion, never the API version.
func TestBackendGate_LabObservedVersions(t *testing.T) {
	tests := []struct {
		version string
		want    backendPath
	}{
		{"V10.4.0.13", backendU4P104},
		{"V10.4.0.4", backendU4P104},
		{"V10.4.0.2", backendLegacy},
		{"V10.3.0.9", backendLegacy},
		{"V10.3.0.1", backendLegacy},
		{"", backendLegacy},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			assert.Equal(t, tt.want, selectBackendPath(backendSelectionProfile{}, tt.version))
			assert.Equal(t, tt.want == backendU4P104, isVersionAtLeast(tt.version, minU4PBackendVersion))
		})
	}
}
