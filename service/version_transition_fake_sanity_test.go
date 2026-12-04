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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFakeUnisphereTransport(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"version":"V10.4.0.4","api_version":"104"}`))
	}))
	defer backend.Close()

	tr := newFakeUnisphereTransport(nil)
	client := &http.Client{Transport: tr}

	get := func(path, method string) *http.Response {
		req, err := http.NewRequest(method, backend.URL+path, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		return resp
	}

	t.Run("pass-through by default", func(t *testing.T) {
		resp := get("/univmax/rest/private/v1/systems/000120000590/volumes", http.MethodPost)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Empty(t, resp.Header.Get(EndpointIDHeader))
	})

	t.Run("private v1 returns induced 404", func(t *testing.T) {
		tr.failPrivateV1With(http.StatusNotFound)
		defer tr.failPrivateV1With(0)
		resp := get("/univmax/rest/private/v1/systems/000120000590/masking-views", http.MethodPost)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		var apiErr types.Error
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&apiErr))
		assert.Equal(t, http.StatusNotFound, apiErr.HTTPStatusCode)

		other := get("/univmax/restapi/100/sloprovisioning/symmetrix/000120000590", http.MethodGet)
		defer func() { _ = other.Body.Close() }()
		assert.Equal(t, http.StatusOK, other.StatusCode, "non private-v1 routes are not affected")
	})

	t.Run("version override and endpoint header", func(t *testing.T) {
		tr.reportVersion("V10.3.0.9", "103")
		tr.setEndpointHeader("000120000590:e5f60708")
		defer tr.reportVersion("", "")
		defer tr.setEndpointHeader("")
		resp := get("/univmax/restapi/version", http.MethodGet)
		defer func() { _ = resp.Body.Close() }()
		var v types.VersionDetails
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&v))
		assert.Equal(t, "103", v.APIVersion)
		assert.Equal(t, "000120000590:e5f60708", resp.Header.Get(EndpointIDHeader))
	})

	assert.Equal(t, 2, tr.privateV1CallCount())
}
