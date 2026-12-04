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
	"errors"
	"net/http"
	"testing"

	types "github.com/dell/gopowermax/v2/types/v100"
)

func TestIsExpectedFileSystemLookupError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "not found message",
			err:  errors.New("Could not find file system"),
			want: true,
		},
		{
			name: "not found status",
			err:  &types.Error{HTTPStatusCode: http.StatusNotFound},
			want: true,
		},
		{
			name: "unsupported file operations",
			err:  errors.New("File operations supported only on EEM"),
			want: true,
		},
		{
			name: "timeout",
			err:  errors.New("request timed out"),
			want: false,
		},
		{
			name: "server error",
			err:  &types.Error{HTTPStatusCode: http.StatusInternalServerError},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isExpectedFileSystemLookupError(tt.err); got != tt.want {
				t.Fatalf("isExpectedFileSystemLookupError() = %v, want %v", got, tt.want)
			}
		})
	}
}
