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
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A partially succeeded CreateVolumes error carries the array's messages and failed steps.
// A transient copy failure must still be reported as Internal so the request is retried.
func TestClassifyCreateVolumeError_PartialSuccessDetailsStayInternal(t *testing.T) {
	err := errors.New("create volumes failed: none succeeded (total=1, partially_succeeded=1, not_run=0): " +
		"volume csi-CSM-clone: status partialSuccess; 0x020e0102: Error creating bulk volumes from snapshot : " +
		"Unable to acquire the Symmetrix device lock; step \"Copy Data from snapshot [111775356673](00143)\" failed")

	result := classifyCreateVolumeError(err)

	assert.Equal(t, codes.Internal, status.Code(result))
	assert.Contains(t, result.Error(), "Unable to acquire the Symmetrix device lock")
}
