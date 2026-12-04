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

package proxy

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/dell/csi-powermax/csireverseproxy/v2/pkg/utils"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var endpointIDValue = regexp.MustCompile(`^[0-9]{12}:[0-9a-f]{8}$`)

const testArrayID = "000000000001"

func writeStatus(w http.ResponseWriter, code int) {
	w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	w.WriteHeader(code)
}

func serveSloprovisioning(t *testing.T, proxy *Proxy) *httptest.ResponseRecorder {
	t.Helper()
	utils.InitializeLock()
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/%s/sloprovisioning/symmetrix/%s", utils.Prefix, "100", testArrayID), nil)
	require.NoError(t, err)
	req.SetBasicAuth("test-username", "test-password")
	rec := httptest.NewRecorder()
	proxy.GetRouter().ServeHTTP(rec, req)
	return rec
}

func TestEndpointFingerprint(t *testing.T) {
	a, _ := url.Parse("https://unisphere-primary:8443")
	b, _ := url.Parse("https://unisphere-backup:8443")

	fpA := endpointFingerprint(*a)
	assert.Regexp(t, `^[0-9a-f]{8}$`, fpA)
	assert.Equal(t, fpA, endpointFingerprint(*a), "fingerprint is deterministic")
	assert.NotEqual(t, fpA, endpointFingerprint(*b), "different endpoints give different fingerprints")
	assert.NotContains(t, fpA, "unisphere")
}

func TestServeReverseProxy_AddsEndpointIDHeaderOnUnisphereSuccess(t *testing.T) {
	server := fakeServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeStatus(w, http.StatusOK)
		_, _ = w.Write([]byte(`{"symmetrixId":"000000000001"}`))
	}))
	proxy, err := createValidProxyConfig(t, server)
	require.NoError(t, err)

	rec := serveSloprovisioning(t, proxy)

	assert.Equal(t, http.StatusOK, rec.Code)
	value := rec.Header().Get(EndpointIDHeader)
	assert.Regexp(t, endpointIDValue, value)
	serverURL, _ := url.Parse(server.URL)
	assert.Equal(t, testArrayID+":"+endpointFingerprint(*serverURL), value)
	assert.NotContains(t, value, serverURL.Host, "header must not expose the endpoint address")
}

func TestServeReverseProxy_AddsEndpointIDHeaderOnUnisphereError(t *testing.T) {
	server := fakeServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeStatus(w, http.StatusNotFound)
		_, _ = w.Write([]byte(`RESTEASY003210: Could not find resource for full path`))
	}))
	proxy, err := createValidProxyConfig(t, server)
	require.NoError(t, err)

	utils.InitializeLock()
	req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/systems/%s/volumes", utils.PrivateV1Prefix, testArrayID), bytes.NewBufferString(`{}`))
	req = mux.SetURLVars(req, map[string]string{"symid": testArrayID})
	req.SetBasicAuth("test-username", "test-password")
	rec := httptest.NewRecorder()
	proxy.GetRouter().ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Regexp(t, endpointIDValue, rec.Header().Get(EndpointIDHeader))
}

func TestServeReverseProxy_HeaderDiffersPerEndpoint(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeStatus(w, http.StatusOK) })
	proxyA, err := createValidProxyConfig(t, fakeServer(t, ok))
	require.NoError(t, err)
	proxyB, err := createValidProxyConfig(t, fakeServer(t, ok))
	require.NoError(t, err)

	valueA := serveSloprovisioning(t, proxyA).Header().Get(EndpointIDHeader)
	valueB := serveSloprovisioning(t, proxyB).Header().Get(EndpointIDHeader)

	require.NotEmpty(t, valueA)
	require.NotEmpty(t, valueB)
	assert.NotEqual(t, valueA, valueB, "a different active endpoint yields a different fingerprint")
	assert.True(t, strings.HasPrefix(valueA, testArrayID+":"))
}

func TestServeReverseProxy_NoEndpointIDHeaderOnProxyGeneratedError(t *testing.T) {
	server := fakeServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeStatus(w, http.StatusOK) }))
	proxy, err := createValidProxyConfig(t, server)
	require.NoError(t, err)
	server.Close() // Unisphere unreachable: the reverse proxy itself answers 502.

	rec := serveSloprovisioning(t, proxy)

	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Empty(t, rec.Header().Get(EndpointIDHeader))
}

func TestEndpointIDModifyResponse_NoSymIDNoHeader(t *testing.T) {
	u, _ := url.Parse("https://unisphere-primary:8443")
	modify := endpointIDModifyResponse(*u)
	req, _ := http.NewRequest(http.MethodGet, "https://unisphere-primary:8443/univmax/restapi/version", nil)
	resp := &http.Response{Header: http.Header{}, Request: req}
	require.NoError(t, modify(resp))
	assert.Empty(t, resp.Header.Get(EndpointIDHeader))
	require.NoError(t, modify(&http.Response{Header: http.Header{}}), "nil request is tolerated")
}

func TestEndpointIDModifyResponse_UsesSymIDHeaderOverride(t *testing.T) {
	u, _ := url.Parse("https://unisphere-primary:8443")
	modify := endpointIDModifyResponse(*u)
	req, _ := http.NewRequest(http.MethodGet, "https://unisphere-primary:8443/univmax/restapi/version", nil)
	req = mux.SetURLVars(req, map[string]string{clientSymID: testArrayID})
	resp := &http.Response{Header: http.Header{}, Request: req}
	require.NoError(t, modify(resp))
	assert.Equal(t, testArrayID+":"+endpointFingerprint(*u), resp.Header.Get(EndpointIDHeader))
}
