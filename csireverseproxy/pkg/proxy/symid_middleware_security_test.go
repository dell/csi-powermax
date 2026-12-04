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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
)

func TestSymIDMiddlewareRejectsMismatchedHeader(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/univmax/restapi/9.1/sloprovisioning/symmetrix/array-a/volume", nil)
	request.Header.Set("symid", "array-b")
	request = mux.SetURLVars(request, map[string]string{"symid": "array-a"})

	handler := (&Proxy{}).symIDMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		symID, ok := (&Proxy{}).getSymID(request)
		if !ok {
			t.Fatal("expected a symid to be available")
		}
		if symID != "array-a" {
			t.Fatalf("expected path symid array-a, got %s", symID)
		}
	}))

	handler.ServeHTTP(httptest.NewRecorder(), request)
}
