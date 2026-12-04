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

// Group B consumers (ER "Affected Code Paths") gate on APIVersion >= 101 and
// already fall back to per-volume calls. They are not wrapped by Tier 1, but
// after any tier invalidates the cache they must pick up the refreshed version.
// Each test runs the consumer once on a cached 10.3 version (bulk path), then
// invalidates the array and runs it again with the endpoint now reporting API
// version 100 (per-volume path).

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/dell/csi-powermax/v2/pkg/symmetrix/mocks"
	types "github.com/dell/gopowermax/v2/types/v100"
	csiaddonsreplication "github.com/csi-addons/spec/lib/go/replication"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
)

func api100Version() *types.VersionDetails {
	return &types.VersionDetails{Version: "V10.0.0.0", APIVersion: "100"}
}

func TestGroupB_SyncRemoteVolumeIdentifiers_UsesRefreshedVersion(t *testing.T) {
	svc, pmaxClient, cleanup := newCSIAddonsTestService(t)
	defer cleanup()
	ctx := context.Background()

	gomock.InOrder(
		pmaxClient.EXPECT().GetVersionDetails(gomock.Any()).Return(api103Version(), nil).Times(1),
		pmaxClient.EXPECT().GetVolumesIdentifiersInStorageGroup(gomock.Any(), symIDLocal, "sg-x").
			Return(&types.Volumev1{Volumes: []types.VolumeEnhanced{}}, nil).Times(1),
		pmaxClient.EXPECT().GetVersionDetails(gomock.Any()).Return(api100Version(), nil).Times(1),
		pmaxClient.EXPECT().GetVolumeIDListInStorageGroup(gomock.Any(), symIDLocal, "sg-x").
			Return([]string{}, nil).Times(1),
	)

	require.NoError(t, svc.syncRemoteVolumeIdentifiers(ctx, symIDLocal, symIDRemote, "sg-x", "5", pmaxClient))
	svc.getVersionCache().InvalidateVersion(symIDLocal, pmaxClient)
	require.NoError(t, svc.syncRemoteVolumeIdentifiers(ctx, symIDLocal, symIDRemote, "sg-x", "5", pmaxClient))
}

func TestGroupB_GetReplicationDestinationInfo_UsesRefreshedVersion(t *testing.T) {
	svc, pmaxClient, cleanup := newCSIAddonsTestService(t)
	defer cleanup()
	srv := NewCSIAddonsReplicationServer(svc)
	ctx := context.Background()
	req := &csiaddonsreplication.GetReplicationDestinationInfoRequest{
		ReplicationSource: vgSource(encodeVolumeGroupID(symIDLocal, "sg-x", "5")),
	}

	pmaxClient.EXPECT().GetVolumeIDListInStorageGroup(gomock.Any(), symIDLocal, "sg-x").Return([]string{validLocalDeviceID}, nil).Times(2)
	pmaxClient.EXPECT().GetRDFDevicePairInfo(gomock.Any(), symIDLocal, "5", validLocalDeviceID).
		Return(&types.RDFDevicePair{RemoteSymmID: symIDRemote, RemoteVolumeName: validRemoteDeviceID, RemoteRdfGroupNumber: 6}, nil).Times(2)
	gomock.InOrder(
		pmaxClient.EXPECT().GetVersionDetails(gomock.Any()).Return(api103Version(), nil).Times(1),
		pmaxClient.EXPECT().GetVolumesIdentifiersInStorageGroup(gomock.Any(), symIDLocal, "sg-x").
			Return(&types.Volumev1{Volumes: []types.VolumeEnhanced{{ID: validLocalDeviceID, Identifier: localVolumeName}}}, nil).Times(1),
		pmaxClient.EXPECT().GetVersionDetails(gomock.Any()).Return(api100Version(), nil).Times(1),
		pmaxClient.EXPECT().GetVolumeByID(gomock.Any(), symIDLocal, validLocalDeviceID).
			Return(&types.Volume{VolumeID: validLocalDeviceID, VolumeIdentifier: localVolumeName}, nil).Times(1),
	)

	_, err := srv.GetReplicationDestinationInfo(ctx, req)
	require.NoError(t, err)
	svc.getVersionCache().InvalidateVersion(symIDLocal, pmaxClient)
	_, err = srv.GetReplicationDestinationInfo(ctx, req)
	require.NoError(t, err)
}

func newDeletionQueueForGroupBTest(vc *versionCache) *deletionQueue {
	return &deletionQueue{
		SymID: "123",
		DeviceList: []*csiDevice{{
			SymID:          "123",
			Status:         deletionRequestStatus{State: deletionStateDeleteVol},
			SymDeviceID:    symDeviceID{DeviceID: "123", IntVal: 123},
			SymVolumeCache: symVolumeCache{volume: &types.Volume{VolumeID: "vol-123"}},
		}},
		lock:         sync.Mutex{},
		versionCache: vc,
	}
}

func TestGroupB_DeletionWorkerDeleteVolumes_UsesRefreshedVersion(t *testing.T) {
	client := mocks.NewMockPmaxClient(gomock.NewController(t))
	client.EXPECT().GetHTTPClient().Return(&http.Client{}).AnyTimes()
	client.EXPECT().GetVolumeByID(gomock.Any(), gomock.Any(), gomock.Any()).Return(&types.Volume{VolumeID: "vol-123"}, nil).AnyTimes()
	client.EXPECT().DeleteVolume(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	gomock.InOrder(
		client.EXPECT().GetVersionDetails(gomock.Any()).Return(api103Version(), nil).Times(1),
		client.EXPECT().GetVolumesByIdentifierMatch(gomock.Any(), "123", gomock.Any()).
			Return(&types.Volumev1{Volumes: []types.VolumeEnhanced{{ID: "vol-123", Identifier: "vol-123"}}}, nil).Times(1),
		client.EXPECT().GetVersionDetails(gomock.Any()).Return(api100Version(), nil).Times(1),
	)

	vc := newVersionCache()
	newDeletionQueueForGroupBTest(vc).deleteVolumes(client)
	vc.InvalidateVersion("123", client)
	newDeletionQueueForGroupBTest(vc).deleteVolumes(client)
	// gomock verifies that the bulk GetVolumesByIdentifierMatch call was made only
	// on the first run, i.e. the second run used the refreshed (API 100) version.
}

func TestGroupB_DeletionWorkerPopulateQueue_UsesRefreshedVersion(t *testing.T) {
	_, pmaxClient, cleanup := newCSIAddonsTestService(t)
	defer cleanup()

	gomock.InOrder(
		pmaxClient.EXPECT().GetVersionDetails(gomock.Any()).Return(api103Version(), nil).Times(1),
		pmaxClient.EXPECT().GetVolumesByIdentifierMatch(gomock.Any(), symIDLocal, gomock.Any()).
			Return(&types.Volumev1{Volumes: []types.VolumeEnhanced{}}, nil).Times(1),
		pmaxClient.EXPECT().GetVersionDetails(gomock.Any()).Return(api100Version(), nil).Times(1),
		pmaxClient.EXPECT().GetVolumeIDList(gomock.Any(), symIDLocal, gomock.Any(), true).Return([]string{}, nil).Times(1),
	)

	vc := newVersionCache()
	worker := &deletionWorker{SymmetrixIDs: []string{symIDLocal}, ClusterPrefix: clusterPrefix, versionCache: vc}
	worker.populateDeletionQueue()
	vc.InvalidateVersion(symIDLocal, pmaxClient)
	worker.populateDeletionQueue()
	// gomock verifies the bulk call on the first run and the per-volume call on the second.
}
