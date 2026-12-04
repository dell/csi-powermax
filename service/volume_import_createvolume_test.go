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
	"strings"
	"testing"

	"github.com/dell/csi-powermax/v2/k8sutils"
	"github.com/dell/csi-powermax/v2/pkg/symmetrix/mocks"
	pmax "github.com/dell/gopowermax/v2"
	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
)

const (
	importVersion104    = "10.4.0.4"
	importVersionLegacy = "10.3.0.0"
)

// recordingCreator stands in for the 10.4 and legacy creators so the tests see exactly what CreateVolume hands them.
type recordingCreator struct {
	path  backendPath
	reqs  []*csi.CreateVolumeRequest
	resp  *csi.CreateVolumeResponse
	err   error
	paths []backendPath
}

func (r *recordingCreator) Create(_ context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	r.reqs = append(r.reqs, req)
	r.paths = append(r.paths, r.path)
	return r.resp, r.err
}

type importCreateEnv struct {
	s       *service
	rec     *record.FakeRecorder
	pmax    *mocks.MockPmaxClient
	creator *recordingCreator
	client  *fake.Clientset
}

// newImportCreateEnv builds a service whose CreateVolume runs against a mock array of the given version, a fake
// Kubernetes API holding pvc (may be nil) and a recording creator that keeps the real path selection.
func newImportCreateEnv(t *testing.T, version string, pvc *corev1.PersistentVolumeClaim) *importCreateEnv {
	t.Helper()
	c := initMockClient(t, adoptSymID)
	t.Cleanup(func() { cleanMockClients(adoptSymID) })
	c.EXPECT().GetVersionDetails(gomock.Any()).AnyTimes().Return(&types.VersionDetails{Version: version, APIVersion: "104"}, nil)

	s, rec := importTestService(t)
	var objs []runtime.Object
	if pvc != nil {
		objs = append(objs, pvc)
	}
	cs := fake.NewSimpleClientset(objs...)
	s.k8sUtils = &k8sutils.K8sUtils{KubernetesClient: &k8sutils.KubernetesClient{ClientSet: cs}}

	rc := &recordingCreator{resp: &csi.CreateVolumeResponse{Volume: &csi.Volume{VolumeId: "csi-CSM-" + adoptVolName + "-" + adoptSymID + "-00B10"}}}
	orig := creatorForFunc
	creatorForFunc = func(svc *service, pc, pc104 pmax.Pmax, symID, reqID string, params map[string]string, inAZ bool, ver string, api int, vcs []*csi.VolumeCapability, cs *csi.VolumeContentSource) (backendPath, volumeCreator) {
		path, _ := orig(svc, pc, pc104, symID, reqID, params, inAZ, ver, api, vcs, cs)
		rc.path = path
		return path, rc
	}
	t.Cleanup(func() { creatorForFunc = orig })
	return &importCreateEnv{s: s, rec: rec, pmax: c, creator: rc, client: cs}
}

func importPVC(annotation string) *corev1.PersistentVolumeClaim {
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "import-pvc-001", Namespace: adoptNS}}
	if annotation != "" {
		pvc.Annotations = map[string]string{importVolumeNameAnnotation: annotation}
	}
	return pvc
}

func eventReasons(events []string) []string {
	var out []string
	for _, e := range events {
		switch {
		case strings.Contains(e, "VolumeImportStarted"):
			out = append(out, "Started")
		case strings.Contains(e, "VolumeImportSucceeded"):
			out = append(out, "Succeeded")
		case strings.Contains(e, "VolumeImportValidationFailed"):
			out = append(out, "ValidationFailed")
		case strings.Contains(e, "VolumeImportFailed"):
			out = append(out, "Failed")
		default:
			out = append(out, e)
		}
	}
	return out
}

// U-C10, U-C11: an annotated PVC is turned into a clone request and handed to the creator the array version selects.
func TestCreateVolumeImportReachesCreatorAsClone(t *testing.T) {
	tests := []struct {
		name     string
		version  string
		wantPath backendPath
	}{
		{name: "10.4 array uses the 10.4 creator", version: importVersion104, wantPath: backendU4P104},
		{name: "legacy array uses the legacy creator", version: importVersionLegacy, wantPath: backendLegacy},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newImportCreateEnv(t, tc.version, importPVC(adoptSymID+"/"+adoptDevID))
			expectSource(env.pmax, importSourceDevice("vm-prod-disk", adoptSrcSG), importSourceHeader())

			resp, err := env.s.CreateVolume(context.Background(), importTestRequest(546*cylinderSizeInBytes))
			require.NoError(t, err)
			assert.Equal(t, env.creator.resp.GetVolume().GetVolumeId(), resp.GetVolume().GetVolumeId())

			require.Len(t, env.creator.reqs, 1)
			assert.Equal(t, tc.wantPath, env.creator.paths[0])
			got := env.creator.reqs[0]
			assert.Equal(t, adoptVolName, got.GetName())
			_, symID, devID, _, _, perr := env.s.parseCsiID(got.GetVolumeContentSource().GetVolume().GetVolumeId())
			require.NoError(t, perr)
			assert.Equal(t, adoptSymID, symID)
			assert.Equal(t, adoptDevID, devID)
			assert.Equal(t, []string{"Started", "Succeeded"}, eventReasons(drainImportEvents(env.rec)))
		})
	}
}

// U-C12: a failure after validation posts exactly one failure event, and a failure before any array call posts one too.
func TestCreateVolumeImportFailureEmitsSingleFailureEvent(t *testing.T) {
	t.Run("device not found on the array", func(t *testing.T) {
		env := newImportCreateEnv(t, importVersion104, importPVC(adoptSymID+"/"+adoptDevID))
		env.pmax.EXPECT().GetVolumeByID(gomock.Any(), adoptSymID, adoptDevID).Return(nil, errors.New("cannot be found"))

		_, err := env.s.CreateVolume(context.Background(), importTestRequest(546*cylinderSizeInBytes))
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		assert.Empty(t, env.creator.reqs)
		assert.Equal(t, []string{"Started", "Failed"}, eventReasons(drainImportEvents(env.rec)))
	})
	t.Run("rejected before the array is read", func(t *testing.T) {
		env := newImportCreateEnv(t, importVersion104, importPVC(adoptSymID+"/"+adoptDevID))
		req := importTestRequest(546 * cylinderSizeInBytes)
		req.Parameters[importEnabledParam] = "false"

		_, err := env.s.CreateVolume(context.Background(), req)
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		assert.Empty(t, env.creator.reqs)
		assert.Equal(t, []string{"ValidationFailed"}, eventReasons(drainImportEvents(env.rec)))
	})
}

// A creator error during clone is reported as VolumeImportFailed, not as a validation failure.
func TestCreateVolumeImportCreatorErrorIsReportedAsFailure(t *testing.T) {
	env := newImportCreateEnv(t, importVersion104, importPVC(adoptSymID+"/"+adoptDevID))
	expectSource(env.pmax, importSourceDevice("vm-prod-disk", adoptSrcSG), importSourceHeader())
	env.creator.resp = nil
	env.creator.err = status.Error(codes.ResourceExhausted, "SRP capacity exhausted")

	_, err := env.s.CreateVolume(context.Background(), importTestRequest(546*cylinderSizeInBytes))
	assert.Equal(t, codes.ResourceExhausted, status.Code(err))
	assert.Equal(t, []string{"Started", "Failed"}, eventReasons(drainImportEvents(env.rec)))
}

// U-C14: when the clone fails at the array the error is returned, only a clone is ever requested, and the failure is reported.
func TestCreateVolumeImportCloneFailureNeverCreatesEmptyVolume(t *testing.T) {
	env := newImportCreateEnv(t, importVersion104, importPVC(adoptSymID+"/"+adoptDevID))
	expectSource(env.pmax, importSourceDevice("vm-prod-disk", adoptSrcSG), importSourceHeader())
	env.creator.resp = nil
	env.creator.err = status.Error(codes.Internal, "snapshot session limit reached")

	_, err := env.s.CreateVolume(context.Background(), importTestRequest(546*cylinderSizeInBytes))
	assert.Equal(t, codes.Internal, status.Code(err))
	require.Len(t, env.creator.reqs, 1, "no second attempt without the clone source")
	assert.NotNil(t, env.creator.reqs[0].GetVolumeContentSource())
	assert.Equal(t, []string{"Started", "Failed"}, eventReasons(drainImportEvents(env.rec)))
}

// U-C13: an import is always SYMID-targeted, so a connectivity error must not fail over to another array.
func TestCreateVolumeImportDoesNotFailOverToAnotherArray(t *testing.T) {
	env := newImportCreateEnv(t, importVersion104, importPVC(adoptSymID+"/"+adoptDevID))
	expectSource(env.pmax, importSourceDevice("vm-prod-disk", adoptSrcSG), importSourceHeader())
	env.creator.resp = nil
	env.creator.err = status.Error(codes.Unavailable, "connection refused")

	_, err := env.s.CreateVolume(context.Background(), importTestRequest(546*cylinderSizeInBytes))
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Len(t, env.creator.reqs, 1)
}

// U-C13: the annotation names a different array than the StorageClass targets.
func TestCreateVolumeImportAnnotationForOtherArrayIsRejected(t *testing.T) {
	env := newImportCreateEnv(t, importVersion104, importPVC("000120009999/"+adoptDevID))

	_, err := env.s.CreateVolume(context.Background(), importTestRequest(546*cylinderSizeInBytes))
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Empty(t, env.creator.reqs)
	assert.Equal(t, []string{"ValidationFailed"}, eventReasons(drainImportEvents(env.rec)))
}

// U-C15: a retry of the same request reaches the creator with the same name and the same clone source, which is
// what the creator's existing idempotency check keys on.
func TestCreateVolumeImportRetryIsIdempotentAtTheCreator(t *testing.T) {
	env := newImportCreateEnv(t, importVersion104, importPVC(adoptSymID+"/"+adoptDevID))
	env.pmax.EXPECT().GetVolumeByID(gomock.Any(), adoptSymID, adoptDevID).Times(2).Return(importSourceDevice("vm-prod-disk", adoptSrcSG), nil)
	env.pmax.EXPECT().GetPrivVolumeByID(gomock.Any(), adoptSymID, adoptDevID).Times(2).Return(importSourceHeader(), nil)

	first, err := env.s.CreateVolume(context.Background(), importTestRequest(546*cylinderSizeInBytes))
	require.NoError(t, err)
	second, err := env.s.CreateVolume(context.Background(), importTestRequest(546*cylinderSizeInBytes))
	require.NoError(t, err)

	assert.Equal(t, first.GetVolume().GetVolumeId(), second.GetVolume().GetVolumeId())
	require.Len(t, env.creator.reqs, 2)
	assert.Equal(t, env.creator.reqs[0].GetName(), env.creator.reqs[1].GetName())
	assert.Equal(t, env.creator.reqs[0].GetVolumeContentSource().GetVolume().GetVolumeId(), env.creator.reqs[1].GetVolumeContentSource().GetVolume().GetVolumeId())
}

// U-C16: a request without an import annotation is provisioned exactly as before.
func TestCreateVolumeWithoutImportAnnotationIsUnchanged(t *testing.T) {
	tests := []struct {
		name   string
		pvc    *corev1.PersistentVolumeClaim
		mutate func(*csi.CreateVolumeRequest)
	}{
		{name: "PVC has no annotation", pvc: importPVC("")},
		{name: "PVC does not exist", pvc: nil},
		{name: "PVC name and namespace not provided", pvc: importPVC(adoptSymID + "/" + adoptDevID), mutate: func(r *csi.CreateVolumeRequest) {
			delete(r.Parameters, CSIPersistentVolumeClaimName)
			delete(r.Parameters, CSIPVCNamespace)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newImportCreateEnv(t, importVersion104, tc.pvc)
			req := importTestRequest(546 * cylinderSizeInBytes)
			if tc.mutate != nil {
				tc.mutate(req)
			}

			_, err := env.s.CreateVolume(context.Background(), req)
			require.NoError(t, err)
			require.Len(t, env.creator.reqs, 1)
			assert.Same(t, req, env.creator.reqs[0], "the request must reach the creator untouched")
			assert.Nil(t, env.creator.reqs[0].GetVolumeContentSource())
			assert.Empty(t, drainImportEvents(env.rec))
		})
	}
}

// A failed PVC lookup must fail the request instead of silently provisioning an empty volume.
func TestCreateVolumePVCLookupErrorFailsRequest(t *testing.T) {
	env := newImportCreateEnv(t, importVersion104, importPVC(adoptSymID+"/"+adoptDevID))
	env.client.PrependReactor("get", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})

	_, err := env.s.CreateVolume(context.Background(), importTestRequest(546*cylinderSizeInBytes))
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Empty(t, env.creator.reqs)
}

// U-C7 additions: capacity edges of the clone request.
func TestImportAsCloneCapacityEdges(t *testing.T) {
	imp := importRequest{SymID: adoptSymID, DevID: adoptDevID}
	source := int64(546) * cylinderSizeInBytes
	tests := []struct {
		name      string
		capacity  *csi.CapacityRange
		wantBytes int64
		wantCode  codes.Code
	}{
		{name: "no capacity range uses the source size", capacity: nil, wantBytes: source},
		{name: "source one byte above the request uses the source size", capacity: &csi.CapacityRange{RequiredBytes: source - 1}, wantBytes: source},
		{name: "limit equal to the source is allowed", capacity: &csi.CapacityRange{RequiredBytes: source - 1, LimitBytes: source}, wantBytes: source},
		{name: "limit one byte below the source is rejected", capacity: &csi.CapacityRange{RequiredBytes: source - 1, LimitBytes: source - 1}, wantCode: codes.OutOfRange},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := initMockClient(t, adoptSymID)
			defer cleanMockClients(adoptSymID)
			expectSource(c, importSourceDevice("vm-prod-disk", adoptSrcSG), importSourceHeader())
			s, _ := importTestService(t)
			req := importTestRequest(0)
			req.CapacityRange = tc.capacity

			out, err := s.importAsClone(context.Background(), req, imp, req.Parameters, c)
			if tc.wantCode != codes.OK {
				assert.Equal(t, tc.wantCode, status.Code(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantBytes, out.GetCapacityRange().GetRequiredBytes())
		})
	}
}

// T-7: import authorization is evaluated before SRP and ServiceLevel provisioning validation.
func TestCreateVolumeImportPrecedesProvisioningValidation(t *testing.T) {
	env := newImportCreateEnv(t, importVersion104, importPVC(adoptSymID+"/"+adoptDevID))
	req := importTestRequest(546 * cylinderSizeInBytes)
	req.Parameters[importEnabledParam] = "false"
	delete(req.Parameters, StoragePoolParam)
	delete(req.Parameters, ServiceLevelParam)

	_, err := env.s.CreateVolume(context.Background(), req)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	assert.Empty(t, env.creator.reqs)
}
