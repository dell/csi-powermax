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
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	types "github.com/dell/gopowermax/v2/types/v100"
)

// fakeUnisphereTransport is a test-only http.RoundTripper that sits in front of
// the gopowermax mock server and simulates Unisphere endpoint transitions
// without modifying the shared gopowermax mock:
//   - private v1 routes can be made to return 404 (route missing on < 10.4.0.4)
//   - the version endpoint can report a different Unisphere version
//   - an X-Dell-Active-Endpoint-ID header can be added to every response
type fakeUnisphereTransport struct {
	base http.RoundTripper

	mu              sync.Mutex
	privateV1Status int
	version         *types.VersionDetails
	versionStatus   int
	endpointHeader  string
	privateV1Calls  int
}

func newFakeUnisphereTransport(base http.RoundTripper) *fakeUnisphereTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &fakeUnisphereTransport{base: base}
}

// failPrivateV1With makes every private v1 request return the given HTTP status.
// A status of 0 restores pass-through behavior.
func (t *fakeUnisphereTransport) failPrivateV1With(status int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.privateV1Status = status
}

// reportVersion makes the version endpoint return the given version details.
// A nil value restores pass-through behavior.
func (t *fakeUnisphereTransport) reportVersion(version, apiVersion string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if version == "" && apiVersion == "" {
		t.version = nil
		return
	}
	t.version = &types.VersionDetails{Version: version, APIVersion: apiVersion}
}

// failVersionWith makes the version endpoint return the given HTTP status.
// A status of 0 restores the configured or pass-through behavior.
func (t *fakeUnisphereTransport) failVersionWith(status int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.versionStatus = status
}

// setEndpointHeader sets the X-Dell-Active-Endpoint-ID value added to responses.
// An empty value removes the header.
func (t *fakeUnisphereTransport) setEndpointHeader(value string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endpointHeader = value
}

func (t *fakeUnisphereTransport) privateV1CallCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.privateV1Calls
}

func (t *fakeUnisphereTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	status := t.privateV1Status
	version := t.version
	versionStatus := t.versionStatus
	header := t.endpointHeader
	isPrivateV1 := strings.Contains(req.URL.Path, "/univmax/rest/private/v1/")
	if isPrivateV1 {
		t.privateV1Calls++
	}
	t.mu.Unlock()

	var resp *http.Response
	switch {
	case isPrivateV1 && status != 0:
		body, _ := json.Marshal(types.Error{
			Message:        fmt.Sprintf("Could not find resource for full path: %s", req.URL.Path),
			HTTPStatusCode: status,
		})
		resp = newFakeResponse(req, status, body)
	case versionStatus != 0 && strings.HasSuffix(req.URL.Path, "/version"):
		body, _ := json.Marshal(types.Error{Message: "version unavailable", HTTPStatusCode: versionStatus})
		resp = newFakeResponse(req, versionStatus, body)
	case version != nil && strings.HasSuffix(req.URL.Path, "/version"):
		body, _ := json.Marshal(version)
		resp = newFakeResponse(req, http.StatusOK, body)
	default:
		var err error
		resp, err = t.base.RoundTrip(req)
		if err != nil {
			return nil, err
		}
	}
	if header != "" {
		resp.Header.Set(EndpointIDHeader, header)
	}
	return resp, nil
}

func newFakeResponse(req *http.Request, status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}
