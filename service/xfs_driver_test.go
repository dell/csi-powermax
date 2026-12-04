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
	"context"
	"errors"
	"testing"

	"github.com/dell/csi-powermax/v2/pkg/symmetrix/mocks"
	"github.com/dell/gofsutil"
	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestValidatePowerMaxXFSFormatVersion(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{name: "absent"},
		{name: "v4", value: gofsutil.XFSFormatVersionV4},
		{name: "v5", value: gofsutil.XFSFormatVersionV5},
		{name: "uppercase v4", value: "V4", wantErr: true},
		{name: "uppercase v5", value: "V5", wantErr: true},
		{name: "v3", value: "v3", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePowerMaxXFSFormatVersion(tt.value)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), gofsutil.XFSFormatVersionV4)
				assert.Contains(t, err.Error(), gofsutil.XFSFormatVersionV5)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestPowerMaxXFSFormatOptions(t *testing.T) {
	options := addPowerMaxXFSFormatOption(
		[]string{"nouuid"},
		gofsutil.XFSFormatVersionV4,
	)
	assert.Equal(t, []string{
		"nouuid",
		gofsutil.XFSFormatVersionPrefix + gofsutil.XFSFormatVersionV4,
	}, options)
}

func TestAddPowerMaxXFSVersionToContext(t *testing.T) {
	context := map[string]string{}
	addPowerMaxXFSVersionToContext(context, map[string]string{
		KeyXFSFormatVersion: gofsutil.XFSFormatVersionV4,
	})
	assert.Equal(t, gofsutil.XFSFormatVersionV4, context[KeyXFSFormatVersion])

	addPowerMaxXFSVersionToContext(context, map[string]string{})
	assert.Equal(t, gofsutil.XFSFormatVersionV4, context[KeyXFSFormatVersion])
}

func TestMapPowerMaxXFSFormatError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		code codes.Code
	}{
		{
			name: "unsupported",
			err:  gofsutil.ErrXFSv4Unsupported,
			code: codes.FailedPrecondition,
		},
		{
			name: "unknown",
			err:  gofsutil.ErrXFSCapabilityUnknown,
			code: codes.FailedPrecondition,
		},
		{
			name: "format option",
			err:  gofsutil.ErrXFSv4FormatOptionRejected,
			code: codes.InvalidArgument,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mapped := mapPowerMaxXFSFormatError(tt.err, "volume-1")
			assert.Equal(t, tt.code, status.Code(mapped))
			assert.Contains(t, mapped.Error(), "XFS V4")
			assert.Contains(t, mapped.Error(), "volume-1")
		})
	}

	assert.True(t, errors.Is(
		gofsutil.ErrXFSv4FormatOptionRejected,
		gofsutil.ErrXFSv4FormatOptionRejected,
	))
}

func resetPowerMaxXFSMockState() {
	gofsutil.GOFSMock.InduceGetDiskFormatError = false
	gofsutil.GOFSMock.InduceGetDiskFormatType = ""
	gofsutil.GOFSMock.InduceGetXFSFormatVersionError = false
	gofsutil.GOFSMock.InduceDetectXFSCapabilityError = false
	gofsutil.GOFSMockXFSFormatVersion = ""
	gofsutil.GOFSMockXFSCapability = nil
}

func setupPowerMaxXFSMock(t *testing.T) {
	t.Helper()
	resetPowerMaxXFSMockState()
	gofsutil.UseMockFS()
	t.Cleanup(resetPowerMaxXFSMockState)
}

func TestValidatePowerMaxExistingXFS(t *testing.T) {
	tests := []struct {
		name          string
		filesystem    string
		diskFormat    string // returned by GetDiskFormat ("" = unformatted)
		diskFormatErr bool   // induce GetDiskFormat error
		xfsVersion    string // returned by GetXFSFormatVersion
		xfsVersionErr bool   // induce GetXFSFormatVersion error
		xfsCap        *gofsutil.XFSCapability
		wantCode      codes.Code // OK means nil error expected
	}{
		{
			name:       "non-xfs filesystem request is skipped",
			filesystem: "ext4",
			wantCode:   codes.OK,
		},
		{
			name:       "unformatted device skips version check",
			filesystem: "xfs",
			diskFormat: "", // GetDiskFormat returns "" → unformatted
			wantCode:   codes.OK,
		},
		{
			name:          "GetDiskFormat error skips version check",
			filesystem:    "xfs",
			diskFormatErr: true,
			wantCode:      codes.OK,
		},
		{
			name:       "non-xfs existing format skips version check",
			filesystem: "xfs",
			diskFormat: "ext4",
			wantCode:   codes.OK,
		},
		{
			name:       "xfs v5 device returns nil",
			filesystem: "xfs",
			diskFormat: "xfs",
			xfsVersion: gofsutil.XFSFormatVersionV5,
			wantCode:   codes.OK,
		},
		{
			name:       "xfs v4 device on v4-capable node returns nil",
			filesystem: "xfs",
			diskFormat: "xfs",
			xfsVersion: gofsutil.XFSFormatVersionV4,
			xfsCap:     &gofsutil.XFSCapability{SupportsV4: true, SupportsV5: true},
			wantCode:   codes.OK,
		},
		{
			name:       "xfs v4 device on v5-only node returns FailedPrecondition",
			filesystem: "xfs",
			diskFormat: "xfs",
			xfsVersion: gofsutil.XFSFormatVersionV4,
			xfsCap:     &gofsutil.XFSCapability{SupportsV4: false, SupportsV5: true},
			wantCode:   codes.FailedPrecondition,
		},
		{
			name:          "GetXFSFormatVersion error returns Internal",
			filesystem:    "xfs",
			diskFormat:    "xfs",
			xfsVersionErr: true,
			wantCode:      codes.Internal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupPowerMaxXFSMock(t)
			gofsutil.GOFSMock.InduceGetDiskFormatError = tt.diskFormatErr
			gofsutil.GOFSMock.InduceGetDiskFormatType = tt.diskFormat
			gofsutil.GOFSMock.InduceGetXFSFormatVersionError = tt.xfsVersionErr
			gofsutil.GOFSMockXFSFormatVersion = tt.xfsVersion
			gofsutil.GOFSMockXFSCapability = tt.xfsCap

			err := validatePowerMaxExistingXFS(
				context.Background(), nil, "/dev/sda", tt.filesystem, "", "vol-1",
			)
			if tt.wantCode == codes.OK {
				assert.NoError(t, err)
			} else {
				assert.Equal(t, tt.wantCode, status.Code(err))
			}
		})
	}
}

// TestPowerMaxXFSReplicationPausedOSChangeMock covers the deterministic
// driver-side portion of ER-95198 AC-023. It does not replace SRDF
// qualification or prove array-side data preservation.
func TestPowerMaxXFSReplicationPausedOSChangeMock(t *testing.T) {
	suspendedClient := mocks.NewMockPmaxClient(gomock.NewController(t))
	suspendedClient.EXPECT().
		GetStorageGroupRDFInfo(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&types.StorageGroupRDFG{States: []string{Suspended}}, nil)
	ok, err := validateRDFState(context.Background(), "array1", Suspend, "sg-1", "1", suspendedClient)
	assert.True(t, ok)
	assert.NoError(t, err)

	// Model the source node becoming V5-only while SRDF remains suspended.
	resumedClient := mocks.NewMockPmaxClient(gomock.NewController(t))
	resumedClient.EXPECT().
		GetStorageGroupRDFInfo(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&types.StorageGroupRDFG{States: []string{Consistent}}, nil)
	ok, err = validateRDFState(context.Background(), "array1", Resume, "sg-1", "1", resumedClient)
	assert.True(t, ok)
	assert.NoError(t, err)

	setupPowerMaxXFSMock(t)
	gofsutil.GOFSMock.InduceGetDiskFormatType = "xfs"
	gofsutil.GOFSMockXFSFormatVersion = gofsutil.XFSFormatVersionV5
	gofsutil.GOFSMockXFSCapability = &gofsutil.XFSCapability{SupportsV4: false, SupportsV5: true}

	err = validatePowerMaxExistingXFS(
		context.Background(), nil, "/dev/replicated-volume", "xfs", "", "volume-1",
	)
	assert.NoError(t, err)
}
