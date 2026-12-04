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
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"testing"

	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/tools/record"
)

func drainEvents(r *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case e := <-r.Events:
			events = append(events, e)
		default:
			return events
		}
	}
}

func TestNextTransitionEpoch_PerArrayMonotonic(t *testing.T) {
	s := &service{}
	assert.Equal(t, uint64(1), s.nextTransitionEpoch(testSymIDA))
	assert.Equal(t, uint64(2), s.nextTransitionEpoch(testSymIDA))
	assert.Equal(t, uint64(1), s.nextTransitionEpoch(testSymIDB), "epochs are per array")

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); s.nextTransitionEpoch(testSymIDB) }()
	}
	wg.Wait()
	assert.Equal(t, uint64(52), s.nextTransitionEpoch(testSymIDB))
}

func TestTransitionLogFields(t *testing.T) {
	f := transitionLogFields(testSymIDA, triggerErrorDriven, 3)
	assert.Equal(t, testSymIDA, f["symID"])
	assert.Equal(t, "error-driven", f["trigger"])
	assert.Equal(t, uint64(3), f["endpoint_transition_epoch"])
	assert.Equal(t, "header-assisted", transitionLogFields(testSymIDA, triggerHeaderAssisted, 1)["trigger"])
}

func TestBackendPathName(t *testing.T) {
	assert.Equal(t, "backendLegacy", backendPathName(backendLegacy))
	assert.Equal(t, "backendU4P104", backendPathName(backendU4P104))
}

func TestControllerEventObjectRef(t *testing.T) {
	s := &service{opts: Opts{NodeName: "node-1"}}

	t.Setenv(EnvPodName, "")
	t.Setenv(EnvDriverNamespace, "")
	ref := s.controllerEventObjectRef()
	assert.Equal(t, "Node", ref.Kind)
	assert.Equal(t, "node-1", ref.Name)

	t.Setenv(EnvPodName, "powermax-controller-0")
	t.Setenv(EnvDriverNamespace, "powermax")
	ref = s.controllerEventObjectRef()
	assert.Equal(t, "Pod", ref.Kind)
	assert.Equal(t, "powermax-controller-0", ref.Name)
	assert.Equal(t, "powermax", ref.Namespace)
}

func TestTier1_EmitsEndpointBehaviorChangedOnce(t *testing.T) {
	recorder := record.NewFakeRecorder(10)
	s := &service{endpointEventRecorder: recorder}
	installCreatorStubs(t, newVersionMismatchError(status.Error(codes.Internal, "x"), notFoundErr()), nil)
	client := newVersionClient(t)
	client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.3.0.9", APIVersion: "103"}, nil).Times(1)
	s.getVersionCache().versionEntries.Store(symmetrixKey(client, testSymIDA), &types.VersionDetails{Version: "V10.4.0.13", APIVersion: "104"})

	_, err := s.createVolumeOnSelectedPath(context.Background(), createVolumeReqForTest(), client, testSymIDA, "req-1", nil, false, "V10.4.0.13", 104)
	require.NoError(t, err)

	events := drainEvents(recorder)
	require.Len(t, events, 1)
	assert.Contains(t, events[0], "Normal EndpointBehaviorChanged")
	assert.Contains(t, events[0], fmt.Sprintf("Array %s endpoint transition detected. Version: V10.4.0.13 → V10.3.0.9. Backend path: backendLegacy.", testSymIDA))
	assert.Equal(t, uint64(2), s.nextTransitionEpoch(testSymIDA), "Tier 1 consumed epoch 1")
}

func TestTier1_FalsePositiveEmitsNoEvent(t *testing.T) {
	recorder := record.NewFakeRecorder(10)
	s := &service{endpointEventRecorder: recorder}
	installCreatorStubs(t, newVersionMismatchError(status.Error(codes.Internal, "x"), notFoundErr()), nil)
	client := newVersionClient(t)
	client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.4.0.13", APIVersion: "104"}, nil).Times(1)
	s.getVersionCache().versionEntries.Store(symmetrixKey(client, testSymIDA), &types.VersionDetails{Version: "V10.4.0.13", APIVersion: "104"})

	_, err := s.createVolumeOnSelectedPath(context.Background(), createVolumeReqForTest(), client, testSymIDA, "req-1", nil, false, "V10.4.0.13", 104)
	require.Error(t, err)
	assert.Empty(t, drainEvents(recorder), "version unchanged: no behavior change event")
}

func TestTier1_RefetchFailureDefersEventUntilVersionKnown(t *testing.T) {
	recorder := record.NewFakeRecorder(10)
	s := &service{endpointEventRecorder: recorder}
	installCreatorStubs(t, newVersionMismatchError(status.Error(codes.Internal, "x"), notFoundErr()), nil)
	client := newVersionClient(t)
	gomock.InOrder(
		client.EXPECT().GetVersionDetails(gomock.Any()).Return(nil, fmt.Errorf("connection refused")),
		client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.3.0.9", APIVersion: "103"}, nil),
	)
	s.getVersionCache().versionEntries.Store(symmetrixKey(client, testSymIDA), &types.VersionDetails{Version: "V10.4.0.13", APIVersion: "104"})

	_, err := s.createVolumeOnSelectedPath(context.Background(), createVolumeReqForTest(), client, testSymIDA, "req-1", nil, false, "V10.4.0.13", 104)
	require.NoError(t, err)
	assert.Empty(t, drainEvents(recorder), "no event while the new version is unknown")

	_, err = s.getVersionCache().getOrFetchVersionDetails(context.Background(), testSymIDA, client)
	require.NoError(t, err)
	events := drainEvents(recorder)
	require.Len(t, events, 1)
	assert.Contains(t, events[0], "V10.4.0.13 → V10.3.0.9")
}

func TestTier2_EmitsEventOnNextRefreshOnlyWhenPathChanges(t *testing.T) {
	t.Run("legacy to 10.4.0.4+ emits", func(t *testing.T) {
		f := newTransportFixture(t)
		recorder := record.NewFakeRecorder(10)
		f.s.endpointEventRecorder = recorder
		f.client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.4.0.13", APIVersion: "104"}, nil).Times(1)
		f.cache(testSymIDA, "V10.3.0.9")
		f.roundTrip(t, testSymIDA+":e5f60708")
		f.roundTrip(t, testSymIDA+":a1b2c3d4")
		assert.Empty(t, drainEvents(recorder), "Tier 2 is lazy: no event until the version is re-fetched")

		_, err := f.s.getVersionCache().getOrFetchVersionDetails(context.Background(), testSymIDA, f.client)
		require.NoError(t, err)
		events := drainEvents(recorder)
		require.Len(t, events, 1)
		assert.Contains(t, events[0], "V10.3.0.9 → V10.4.0.13. Backend path: backendU4P104.")
	})

	t.Run("legacy to legacy emits nothing", func(t *testing.T) {
		f := newTransportFixture(t)
		recorder := record.NewFakeRecorder(10)
		f.s.endpointEventRecorder = recorder
		f.client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.3.0.9", APIVersion: "103"}, nil).Times(1)
		f.cache(testSymIDA, "V10.3.0.9")
		f.roundTrip(t, testSymIDA+":e5f60708")
		f.roundTrip(t, testSymIDA+":9a8b7c6d")
		_, err := f.s.getVersionCache().getOrFetchVersionDetails(context.Background(), testSymIDA, f.client)
		require.NoError(t, err)
		assert.Empty(t, drainEvents(recorder))
	})
}

func TestEndpointEvents_ContainNoSecrets(t *testing.T) {
	pwBytes := make([]byte, 8)
	_, err := rand.Read(pwBytes)
	require.NoError(t, err)
	pw := hex.EncodeToString(pwBytes)
	recorder := record.NewFakeRecorder(10)
	s := &service{endpointEventRecorder: recorder, opts: Opts{Endpoint: "https://unisphere-primary:8443", User: "smc", Password: pw}}
	s.handleVersionRefresh(testSymIDA, pendingTransition{
		old:     &types.VersionDetails{Version: "V10.4.0.13"},
		trigger: triggerErrorDriven,
		epoch:   1,
	}, &types.VersionDetails{Version: "V10.3.0.9"})

	events := drainEvents(recorder)
	require.Len(t, events, 1)
	for _, secret := range []string{"unisphere-primary", "8443", "smc", pw, "http"} {
		assert.False(t, strings.Contains(events[0], secret), "event must not contain %q", secret)
	}
	f := transitionLogFields(testSymIDA, triggerErrorDriven, 1)
	for _, v := range f {
		assert.NotContains(t, fmt.Sprint(v), pw)
	}
}

func TestStop_ShutsDownEndpointEventBroadcaster(t *testing.T) {
	bc := record.NewBroadcaster()
	s := &service{endpointEventBroadcaster: bc}
	s.Stop()
	assert.Nil(t, s.endpointEventBroadcaster)
}

// The deletion worker and other consumers may build their own versionCache;
// without a refresh hook the cache must still work.
func TestVersionCache_NoRefreshHookIsSafe(t *testing.T) {
	client := newVersionClient(t)
	client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.3.0.9"}, nil)
	vc := newVersionCache()
	vc.versionEntries.Store(symmetrixKey(client, testSymIDA), &types.VersionDetails{Version: "V10.4.0.13"})
	vc.invalidateForTransition(testSymIDA, client, triggerErrorDriven, 1)
	_, err := vc.getOrFetchVersionDetails(context.Background(), testSymIDA, client)
	require.NoError(t, err)
}

func TestHandleVersionRefresh_NoPreviousVersionEmitsNoEvent(t *testing.T) {
	recorder := record.NewFakeRecorder(10)
	s := &service{endpointEventRecorder: recorder}
	s.handleVersionRefresh(testSymIDA, pendingTransition{trigger: triggerErrorDriven, epoch: 1}, &types.VersionDetails{Version: "V10.4.0.13"})
	assert.Empty(t, drainEvents(recorder))
}

func TestDescribeRequestError(t *testing.T) {
	assert.Equal(t, "HTTP 503", describeRequestError(&types.Error{HTTPStatusCode: 503, Message: "https://host/secret"}))
	assert.Equal(t, "request failed", describeRequestError(fmt.Errorf("Get \"https://unisphere:8443/x\": dial tcp refused")))
}
