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
	"net/http"
	"sync"
	"testing"

	"github.com/dell/csi-powermax/v2/pkg/symmetrix/mocks"
	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testSymIDA = "000120000590"
	testSymIDB = "000220000123"
)

func newVersionCacheTestClient(t *testing.T) *mocks.MockPmaxClient {
	t.Helper()
	ctrl := gomock.NewController(t)
	client := mocks.NewMockPmaxClient(ctrl)
	httpClient := &http.Client{}
	client.EXPECT().GetHTTPClient().Return(httpClient).AnyTimes()
	return client
}

func TestVersionCache_InvalidateVersion_RemovesBothEntriesAndRefetches(t *testing.T) {
	ctx := context.Background()
	client := newVersionCacheTestClient(t)
	gomock.InOrder(
		client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.4.0.4", APIVersion: "104"}, nil),
		client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.3.0.9", APIVersion: "103"}, nil),
	)
	client.EXPECT().GetSymmetrixByID(gomock.Any(), testSymIDA).Return(&types.Symmetrix{SymmetrixID: testSymIDA, Microcode: "6079"}, nil).Times(2)

	vc := newVersionCache()
	v, err := vc.getOrFetchVersionDetails(ctx, testSymIDA, client)
	require.NoError(t, err)
	assert.Equal(t, "104", v.APIVersion)
	_, err = vc.getOrFetchSymmetrix(ctx, testSymIDA, client)
	require.NoError(t, err)

	vc.InvalidateVersion(testSymIDA, client)

	_, ok := vc.versionEntries.Load(symmetrixKey(client, testSymIDA))
	assert.False(t, ok, "version entry must be removed")
	_, ok = vc.symmetrixEntries.Load(symmetrixKey(client, testSymIDA))
	assert.False(t, ok, "symmetrix entry must be removed")

	v, err = vc.getOrFetchVersionDetails(ctx, testSymIDA, client)
	require.NoError(t, err)
	assert.Equal(t, "103", v.APIVersion, "next lookup must re-fetch from the active endpoint")
	_, err = vc.getOrFetchSymmetrix(ctx, testSymIDA, client)
	require.NoError(t, err)
}

func TestVersionCache_InvalidateVersion_DoesNotAffectOtherArrays(t *testing.T) {
	ctx := context.Background()
	client := newVersionCacheTestClient(t)
	client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.4.0.4", APIVersion: "104"}, nil).Times(2)

	vc := newVersionCache()
	_, err := vc.getOrFetchVersionDetails(ctx, testSymIDA, client)
	require.NoError(t, err)
	_, err = vc.getOrFetchVersionDetails(ctx, testSymIDB, client)
	require.NoError(t, err)

	vc.InvalidateVersion(testSymIDA, client)

	v, ok := vc.versionEntries.Load(symmetrixKey(client, testSymIDB))
	require.True(t, ok, "other array's entry must remain cached")
	assert.Equal(t, "104", v.(*types.VersionDetails).APIVersion)
}

func TestVersionCache_InvalidateVersion_NoEntryIsNoop(t *testing.T) {
	client := newVersionCacheTestClient(t)
	vc := newVersionCache()
	assert.NotPanics(t, func() { vc.InvalidateVersion(testSymIDA, client) })
}

func TestVersionCache_InvalidateVersion_Concurrent(t *testing.T) {
	ctx := context.Background()
	client := newVersionCacheTestClient(t)
	client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.4.0.4", APIVersion: "104"}, nil).AnyTimes()

	vc := newVersionCache()
	_, err := vc.getOrFetchVersionDetails(ctx, testSymIDA, client)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			vc.InvalidateVersion(testSymIDA, client)
		}()
		go func() {
			defer wg.Done()
			_, _ = vc.getOrFetchVersionDetails(ctx, testSymIDA, client)
		}()
	}
	wg.Wait()

	vc.InvalidateVersion(testSymIDA, client)
	_, ok := vc.versionEntries.Load(symmetrixKey(client, testSymIDA))
	assert.False(t, ok)
}
