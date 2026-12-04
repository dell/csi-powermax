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
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/dell/csi-powermax/v2/pkg/symmetrix/mocks"
	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// headerRoundTripper returns a 200 response carrying the configured endpoint header.
type headerRoundTripper struct {
	mu     sync.Mutex
	header string
	status int
	err    error
}

func (h *headerRoundTripper) set(header string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.header = header
}

func (h *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return nil, h.err
	}
	status := h.status
	if status == 0 {
		status = http.StatusOK
	}
	resp := &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: req}
	if h.header != "" {
		resp.Header.Set(EndpointIDHeader, h.header)
	}
	return resp, nil
}

type transportFixture struct {
	s      *service
	client *mocks.MockPmaxClient
	base   *headerRoundTripper
	tr     *endpointTransitionTransport
}

func newTransportFixture(t *testing.T) *transportFixture {
	t.Helper()
	client := mocks.NewMockPmaxClient(gomock.NewController(t))
	client.EXPECT().GetHTTPClient().Return(&http.Client{}).AnyTimes()
	s := &service{}
	base := &headerRoundTripper{}
	return &transportFixture{s: s, client: client, base: base, tr: newEndpointTransitionTransport(s, client, base)}
}

func (f *transportFixture) cache(symID, version string) {
	f.s.getVersionCache().versionEntries.Store(symmetrixKey(f.client, symID), &types.VersionDetails{Version: version, APIVersion: "104"})
}

func (f *transportFixture) cached(symID string) bool {
	_, ok := f.s.getVersionCache().versionEntries.Load(symmetrixKey(f.client, symID))
	return ok
}

func (f *transportFixture) roundTrip(t *testing.T, header string) {
	t.Helper()
	f.base.set(header)
	req, err := http.NewRequest(http.MethodGet, "https://proxy/univmax/restapi/100/sloprovisioning/symmetrix/"+testSymIDA, nil)
	require.NoError(t, err)
	resp, err := f.tr.RoundTrip(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
}

func TestEndpointTransitionTransport(t *testing.T) {
	const fpPrimary, fpBackup = "a1b2c3d4", "e5f60708"
	hdr := func(symID, fp string) string { return symID + ":" + fp }

	t.Run("first observation only records the fingerprint", func(t *testing.T) {
		f := newTransportFixture(t)
		f.cache(testSymIDA, "V10.3.0.9")
		f.roundTrip(t, hdr(testSymIDA, fpBackup))
		assert.True(t, f.cached(testSymIDA))
		assert.Equal(t, fpBackup, f.tr.fingerprint(testSymIDA))
	})

	t.Run("failback: fingerprint change with legacy-class cache invalidates", func(t *testing.T) {
		f := newTransportFixture(t)
		f.cache(testSymIDA, "V10.3.0.9")
		f.roundTrip(t, hdr(testSymIDA, fpBackup))
		f.roundTrip(t, hdr(testSymIDA, fpPrimary))
		assert.False(t, f.cached(testSymIDA))
		assert.Equal(t, fpPrimary, f.tr.fingerprint(testSymIDA))
	})

	t.Run("V10.4.0.2 reports API 104 but is legacy-class: invalidates", func(t *testing.T) {
		f := newTransportFixture(t)
		f.cache(testSymIDA, "V10.4.0.2")
		f.roundTrip(t, hdr(testSymIDA, fpBackup))
		f.roundTrip(t, hdr(testSymIDA, fpPrimary))
		assert.False(t, f.cached(testSymIDA))
	})

	t.Run("same-version failover on 10.4.0.4+ updates fingerprint without invalidating", func(t *testing.T) {
		f := newTransportFixture(t)
		f.cache(testSymIDA, "V10.4.0.13")
		f.roundTrip(t, hdr(testSymIDA, fpPrimary))
		f.roundTrip(t, hdr(testSymIDA, fpBackup))
		assert.True(t, f.cached(testSymIDA))
		assert.Equal(t, fpBackup, f.tr.fingerprint(testSymIDA))
	})

	t.Run("legacy-class to legacy-class failover invalidates once", func(t *testing.T) {
		f := newTransportFixture(t)
		f.cache(testSymIDA, "V10.3.0.9")
		f.roundTrip(t, hdr(testSymIDA, fpPrimary))
		f.roundTrip(t, hdr(testSymIDA, "9a8b7c6d"))
		assert.False(t, f.cached(testSymIDA))
		f.cache(testSymIDA, "V10.3.0.9") // next RPC re-fetched the same legacy version
		f.roundTrip(t, hdr(testSymIDA, "9a8b7c6d"))
		assert.True(t, f.cached(testSymIDA), "no further invalidation while the fingerprint is stable")
	})

	t.Run("in-place upgrade with unchanged endpoint URL is not detected (UC-6 limitation)", func(t *testing.T) {
		f := newTransportFixture(t)
		f.cache(testSymIDA, "V10.3.0.9")
		f.roundTrip(t, hdr(testSymIDA, fpPrimary))
		f.roundTrip(t, hdr(testSymIDA, fpPrimary))
		assert.True(t, f.cached(testSymIDA))
		details, ok := f.s.getVersionCache().versionEntries.Load(symmetrixKey(f.client, testSymIDA))
		require.True(t, ok)
		assert.Equal(t, "V10.3.0.9", details.(*types.VersionDetails).Version, "cache keeps the pre-upgrade version until the URL changes")
	})

	t.Run("steady state, missing header and malformed header are no-ops", func(t *testing.T) {
		f := newTransportFixture(t)
		f.cache(testSymIDA, "V10.3.0.9")
		f.roundTrip(t, hdr(testSymIDA, fpPrimary))
		f.roundTrip(t, hdr(testSymIDA, fpPrimary))
		f.roundTrip(t, "")
		for _, bad := range []string{"invalid-no-colon", testSymIDA + ":XYZ", "12:a1b2c3d4", testSymIDA + ":a1b2c3d4e5", testSymIDA + ":A1B2C3D4"} {
			f.roundTrip(t, bad)
		}
		assert.True(t, f.cached(testSymIDA))
		assert.Equal(t, fpPrimary, f.tr.fingerprint(testSymIDA))
	})

	t.Run("fingerprint change without a cache entry only records it", func(t *testing.T) {
		f := newTransportFixture(t)
		f.roundTrip(t, hdr(testSymIDA, fpPrimary))
		f.roundTrip(t, hdr(testSymIDA, fpBackup))
		assert.False(t, f.cached(testSymIDA))
		assert.Equal(t, fpBackup, f.tr.fingerprint(testSymIDA))
	})

	t.Run("arrays are tracked independently", func(t *testing.T) {
		f := newTransportFixture(t)
		f.cache(testSymIDA, "V10.3.0.9")
		f.cache(testSymIDB, "V10.3.0.9")
		f.roundTrip(t, hdr(testSymIDA, fpBackup))
		f.roundTrip(t, hdr(testSymIDB, fpBackup))
		f.roundTrip(t, hdr(testSymIDA, fpPrimary))
		assert.False(t, f.cached(testSymIDA))
		assert.True(t, f.cached(testSymIDB))
	})

	t.Run("proxy-generated error without header keeps the cache (AC-006)", func(t *testing.T) {
		f := newTransportFixture(t)
		f.cache(testSymIDA, "V10.4.0.13")
		f.roundTrip(t, hdr(testSymIDA, fpPrimary))
		f.base.status = http.StatusBadGateway
		f.roundTrip(t, "")
		assert.True(t, f.cached(testSymIDA))
	})

	t.Run("transport errors are returned unchanged", func(t *testing.T) {
		f := newTransportFixture(t)
		f.base.err = errors.New("connection refused")
		req, _ := http.NewRequest(http.MethodGet, "https://proxy/x", nil)
		resp, err := f.tr.RoundTrip(req)
		assert.Nil(t, resp)
		assert.EqualError(t, err, "connection refused")
	})

	t.Run("concurrent round trips are safe", func(t *testing.T) {
		f := newTransportFixture(t)
		f.cache(testSymIDA, "V10.3.0.9")
		var wg sync.WaitGroup
		for i := 0; i < 40; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				fp := fpPrimary
				if i%2 == 0 {
					fp = fpBackup
				}
				req, _ := http.NewRequest(http.MethodGet, "https://proxy/x", nil)
				resp, err := newHeaderResponse(f, req, hdr(testSymIDA, fp))
				if err == nil {
					_ = resp.Body.Close()
				}
			}(i)
		}
		wg.Wait()
	})
}

// newHeaderResponse runs observe directly so concurrent goroutines do not race
// on the shared base round tripper's header setting.
func newHeaderResponse(f *transportFixture, req *http.Request, header string) (*http.Response, error) {
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: req}
	resp.Header.Set(EndpointIDHeader, header)
	f.tr.observe(req.Context(), resp)
	return resp, nil
}

func TestInstallEndpointTransitionTransport(t *testing.T) {
	t.Run("wraps the client transport once", func(t *testing.T) {
		hc := &http.Client{}
		client := mocks.NewMockPmaxClient(gomock.NewController(t))
		client.EXPECT().GetHTTPClient().Return(hc).AnyTimes()
		s := &service{}

		s.installEndpointTransitionTransport(client)
		first, ok := hc.Transport.(*endpointTransitionTransport)
		require.True(t, ok)
		assert.Equal(t, http.DefaultTransport, first.base, "nil transport falls back to the default transport")

		s.installEndpointTransitionTransport(client)
		assert.Same(t, first, hc.Transport, "installing twice does not double-wrap")
	})

	t.Run("keeps an existing transport as base", func(t *testing.T) {
		orig := &http.Transport{}
		hc := &http.Client{Transport: orig}
		client := mocks.NewMockPmaxClient(gomock.NewController(t))
		client.EXPECT().GetHTTPClient().Return(hc).AnyTimes()
		(&service{}).installEndpointTransitionTransport(client)
		tr, ok := hc.Transport.(*endpointTransitionTransport)
		require.True(t, ok)
		assert.Same(t, orig, tr.base)
	})

	t.Run("nil client or nil http client is a no-op", func(t *testing.T) {
		assert.NotPanics(t, func() { (&service{}).installEndpointTransitionTransport(nil) })
		client := mocks.NewMockPmaxClient(gomock.NewController(t))
		client.EXPECT().GetHTTPClient().Return(nil).AnyTimes()
		assert.NotPanics(t, func() { (&service{}).installEndpointTransitionTransport(client) })
	})
}

// After Tier 2 invalidates on failback, the next CSI RPC re-fetches through the
// existing cache-miss path and moves to the 10.4 backend (ER FR-2.3).
func TestEndpointTransitionTransport_FailbackThenLazyRefetchSelects104(t *testing.T) {
	f := newTransportFixture(t)
	f.client.EXPECT().GetVersionDetails(gomock.Any()).Return(&types.VersionDetails{Version: "V10.4.0.13", APIVersion: "104"}, nil).Times(1)
	f.cache(testSymIDA, "V10.3.0.9")
	assert.Equal(t, backendLegacy, selectBackendPath(backendSelectionProfile{}, "V10.3.0.9"))

	f.roundTrip(t, testSymIDA+":e5f60708")
	f.roundTrip(t, testSymIDA+":a1b2c3d4")

	details, err := f.s.getVersionCache().getOrFetchVersionDetails(context.Background(), testSymIDA, f.client)
	require.NoError(t, err)
	assert.Equal(t, backendU4P104, selectBackendPath(backendSelectionProfile{}, details.Version))
}
