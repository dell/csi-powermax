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
	"testing"

	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A target created by this request is not mistaken for a blank repeat when the copy step is
// worded differently, and cleanup failures stay retryable (defect #1093).

const createStepDescription = "Create [1] volume, add volume to storage group, and set identifier"

func TestCreatedWithAllStepsSuccessful(t *testing.T) {
	tests := []struct {
		name  string
		steps []types.ResponseStep
		want  bool
	}{
		{name: "no steps", want: false},
		{name: "create and an unrecognised data step", steps: []types.ResponseStep{
			{Status: "success", Description: createStepDescription},
			{Status: "SUCCESS", Description: "Transfer data from snapshot [111775356673](00143)"},
		}, want: true},
		{name: "create only", steps: []types.ResponseStep{{Status: "success", Description: " " + createStepDescription}}, want: true},
		{name: "create and a failed step", steps: []types.ResponseStep{
			{Status: "success", Description: createStepDescription},
			{Status: "failed", Description: "Transfer data from snapshot"},
		}, want: false},
		{name: "create and an in-progress step", steps: []types.ResponseStep{
			{Status: "success", Description: createStepDescription},
			{Status: "in_progress", Description: "Transfer data from snapshot"},
		}, want: false},
		{name: "successful steps without a create step", steps: []types.ResponseStep{{Status: "success", Description: "Transfer data"}}, want: false},
		{name: "failed create step", steps: []types.ResponseStep{{Status: "failed", Description: createStepDescription}}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, createdWithAllStepsSuccessful(types.CreateVolumeResponseItem{Status: "success", Steps: tc.steps}))
		})
	}
}

func TestDeviceIDOf(t *testing.T) {
	assert.Empty(t, deviceIDOf(types.CreateVolumeResponseItem{}))
	assert.Equal(t, "001A5", deviceIDOf(types.CreateVolumeResponseItem{Volume: &types.VolumeRefResponse{ID: "001A5"}}))
}

func TestNeedsCopyVerification_UnrecognisedCopyStepOnCreatedTarget(t *testing.T) {
	snapshot := &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: "s"}}}
	creator := &u4p104VolumeCreator{apiVersion: copyStepVerifiedAPIVersion}

	created := types.CreateVolumeResponseItem{Status: "success", Volume: &types.VolumeRefResponse{ID: "001A5"}, Steps: []types.ResponseStep{
		{Status: "success", Description: createStepDescription},
		{Status: "success", Description: "Transfer data from snapshot [111775356673](00143)"},
	}}
	assert.False(t, creator.needsCopyVerification(context.Background(), created, snapshot), "a target created with every step successful is accepted")

	repeat := types.CreateVolumeResponseItem{Status: "success", Volume: &types.VolumeRefResponse{ID: "001A4"}}
	assert.True(t, creator.needsCopyVerification(context.Background(), repeat, snapshot), "a step-less repeat is still rejected")
}

func TestU4P104VolumeCreator_UnrecognisedCopyStepOnCreatedTargetIsAccepted(t *testing.T) {
	resetPendingPartialTargets(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const symmetrixID = "000197900049"
	creator, mc, deps := newVerifyingCreator(ctrl, symmetrixID)
	resp := successCreateResponse("001A5")
	resp.Results.Result[0].Steps = []types.ResponseStep{
		{Status: "success", Description: createStepDescription},
		{Status: "success", Description: "Transfer data from snapshot [111775356673](00143)"},
	}
	mc.EXPECT().GetSnapshotInfo(gomock.Any(), symmetrixID, "00SRC", "mysnap").Return(mockSnapshotInfo("mysnap"), nil)
	mc.EXPECT().CreateVolume(gomock.Any(), symmetrixID, gomock.Any(), gomock.Any()).Return(resp, nil)

	got, err := creator.Create(context.Background(), snapshotCreateRequest(symmetrixID, "00SRC", "mysnap"))

	assert.NoError(t, err)
	assert.Contains(t, got.Volume.VolumeId, "001A5")
	assert.Empty(t, deps.calls, "a target created by this request must not be removed")
}

func TestRejectUnverifiedTarget_WithoutCleanerIsInternal(t *testing.T) {
	resetPendingPartialTargets(t)
	creator := &u4p104VolumeCreator{s: &mockU4P104ServiceDeps{}, symmetrixID: "000197900049"}

	err := creator.rejectUnverifiedTarget(context.Background(), "vol", "csi--vol", partialTargetDevID)

	assert.Equal(t, codes.Internal, status.Code(err), "without a guard the retry is not protected, so the error must not invite one")
	assert.Contains(t, err.Error(), "cleanup is not supported")
	_, recorded := pendingPartialTargets.get(creator.partialTargetKey("csi--vol"))
	assert.False(t, recorded)
}
