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

	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestImportRequestFor(t *testing.T) {
	const ns, name = "mtv-system", "import-pvc-001"
	const annotated = "000120001965/00A3F"
	pvcWith := func(value string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns,
			Annotations: map[string]string{importVolumeNameAnnotation: value}}}
	}
	base := func() map[string]string {
		return map[string]string{
			CSIPersistentVolumeClaimName: name,
			CSIPVCNamespace:              ns,
			SymmetrixIDParam:             "000120001965",
			StoragePoolParam:             "SRP_1",
			ServiceLevelParam:            "Optimized",
			importEnabledParam:           "true",
			importAllowedNamespacesParam: "migration, mtv-system",
		}
	}
	tests := []struct {
		name     string
		client   *fake.Clientset
		mutate   func(map[string]string)
		wantCode codes.Code
		wantImp  bool
	}{
		{name: "no annotation means no import", client: fake.NewSimpleClientset(&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}),
			mutate: func(_ map[string]string) {}, wantCode: codes.OK},
		{name: "valid request in allowed namespace", client: fake.NewSimpleClientset(pvcWith(annotated)),
			mutate: func(_ map[string]string) {}, wantCode: codes.OK, wantImp: true},
		{name: "empty annotation rejected", client: fake.NewSimpleClientset(pvcWith("")),
			mutate: func(_ map[string]string) {}, wantCode: codes.InvalidArgument},
		{name: "malformed annotation rejected", client: fake.NewSimpleClientset(pvcWith("invalid-format")),
			mutate: func(_ map[string]string) {}, wantCode: codes.InvalidArgument},
		{name: "SYMID missing rejected", client: fake.NewSimpleClientset(pvcWith(annotated)),
			mutate: func(p map[string]string) { delete(p, SymmetrixIDParam) }, wantCode: codes.InvalidArgument},
		{name: "SYMID mismatch rejected", client: fake.NewSimpleClientset(pvcWith(annotated)),
			mutate: func(p map[string]string) { p[SymmetrixIDParam] = "000120001836" }, wantCode: codes.InvalidArgument},
		{name: "importEnabled missing rejected", client: fake.NewSimpleClientset(pvcWith(annotated)),
			mutate: func(p map[string]string) { delete(p, importEnabledParam) }, wantCode: codes.PermissionDenied},
		{name: "importEnabled false rejected", client: fake.NewSimpleClientset(pvcWith(annotated)),
			mutate: func(p map[string]string) { p[importEnabledParam] = "false" }, wantCode: codes.PermissionDenied},
		{name: "namespace not on allow-list rejected", client: fake.NewSimpleClientset(pvcWith(annotated)),
			mutate: func(p map[string]string) { p[importAllowedNamespacesParam] = "migration" }, wantCode: codes.PermissionDenied},
		{name: "empty allow-list rejected", client: fake.NewSimpleClientset(pvcWith(annotated)),
			mutate: func(p map[string]string) { p[importAllowedNamespacesParam] = "" }, wantCode: codes.PermissionDenied},
		{name: "SRP missing rejected", client: fake.NewSimpleClientset(pvcWith(annotated)),
			mutate: func(p map[string]string) { delete(p, StoragePoolParam) }, wantCode: codes.InvalidArgument},
		{name: "ServiceLevel missing rejected", client: fake.NewSimpleClientset(pvcWith(annotated)),
			mutate: func(p map[string]string) { delete(p, ServiceLevelParam) }, wantCode: codes.InvalidArgument},
		{name: "authorization precedes SRP check", client: fake.NewSimpleClientset(pvcWith(annotated)),
			mutate: func(p map[string]string) { delete(p, StoragePoolParam); p[importEnabledParam] = "false" }, wantCode: codes.PermissionDenied},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := base()
			tc.mutate(params)
			imp, err := importRequestFor(context.Background(), tc.client, params)
			assert.Equal(t, tc.wantCode, status.Code(err), "error: %v", err)
			if tc.wantImp {
				require.NotNil(t, imp)
				assert.Equal(t, importRequest{SymID: "000120001965", DevID: "00A3F"}, *imp)
			} else {
				assert.Nil(t, imp)
			}
		})
	}
}

func TestValidateImportDevice(t *testing.T) {
	const symID, devID = "000120001965", "00A3F"
	newDevice := func() (*types.VolumeHeader, *types.Volume) {
		hdr := &types.VolumeHeader{FBA: true, FastStorageGroup: "src-sg"}
		vol := &types.Volume{VolumeID: devID, VolumeIdentifier: "foreign-lun", CapacityCYL: 546}
		return hdr, vol
	}
	tests := []struct {
		name    string
		mutate  func(*types.VolumeHeader, *types.Volume)
		wantErr string
	}{
		{name: "clean FBA device is eligible", mutate: func(_ *types.VolumeHeader, _ *types.Volume) {}},
		{name: "CKD device rejected", mutate: func(h *types.VolumeHeader, _ *types.Volume) { h.FBA, h.CKD = false, true }, wantErr: "CKD (mainframe) device"},
		{name: "non-FBA non-CKD device rejected", mutate: func(h *types.VolumeHeader, _ *types.Volume) { h.FBA = false }, wantErr: "not an FBA block device"},
		{name: "VVol device rejected", mutate: func(h *types.VolumeHeader, _ *types.Volume) { h.VVol = true }, wantErr: "VVol device"},
		{name: "BCV device rejected", mutate: func(h *types.VolumeHeader, _ *types.Volume) { h.BCV = true }, wantErr: "system or internal device"},
		{name: "private device rejected", mutate: func(h *types.VolumeHeader, _ *types.Volume) { h.Private = true }, wantErr: "system or internal device"},
		{name: "data device rejected", mutate: func(h *types.VolumeHeader, _ *types.Volume) { h.DataDev = true }, wantErr: "system or internal device"},
		{name: "system resource rejected", mutate: func(h *types.VolumeHeader, _ *types.Volume) { h.SystemResource = true }, wantErr: "system or internal device"},
		{name: "encapsulated device rejected", mutate: func(h *types.VolumeHeader, _ *types.Volume) { h.Encapsulated = true }, wantErr: "externally encapsulated device"},
		{name: "mobility ID device rejected", mutate: func(h *types.VolumeHeader, _ *types.Volume) { h.MobilityID = true }, wantErr: "Mobility ID device"},
		{name: "already CSI managed rejected", mutate: func(_ *types.VolumeHeader, v *types.Volume) { v.VolumeIdentifier = "csi-CSM-pvc-existing" }, wantErr: "already managed by Kubernetes"},
		{name: "SRDF protected rejected", mutate: func(_ *types.VolumeHeader, v *types.Volume) {
			v.RDFGroupIDList = []types.RDFGroupID{{RDFGroupNumber: 1}}
		}, wantErr: "SRDF-protected"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hdr, vol := newDevice()
			tc.mutate(hdr, vol)
			err := validateImportDevice(symID, devID, hdr, vol)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, codes.FailedPrecondition, status.Code(err))
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestImportSourceAuthorize(t *testing.T) {
	const symID, devID = "000120001965", "00A3F"
	tests := []struct {
		name     string
		allowed  string
		deviceSG []string
		wantCode codes.Code
	}{
		{name: "device in approved SG", allowed: "mtv-staging-SG, other", deviceSG: []string{"mtv-staging-SG"}, wantCode: codes.OK},
		{name: "device in unapproved SG rejected", allowed: "mtv-staging-SG", deviceSG: []string{"prod-SG"}, wantCode: codes.PermissionDenied},
		{name: "device in no SG rejected", allowed: "mtv-staging-SG", deviceSG: nil, wantCode: codes.PermissionDenied},
		{name: "allow-list not set rejected", allowed: "", deviceSG: []string{"mtv-staging-SG"}, wantCode: codes.PermissionDenied},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]string{importSourceStorageGroupsParam: tc.allowed}
			err := importSourceAuthorize(params, symID, devID, tc.deviceSG)
			assert.Equal(t, tc.wantCode, status.Code(err), "error: %v", err)
		})
	}
}

func TestParseImportAnnotation(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    importRequest
		wantErr bool
	}{
		{name: "valid symid and devid", value: "000120001965/00A3F", want: importRequest{SymID: "000120001965", DevID: "00A3F"}},
		{name: "devid normalised to upper case", value: "000120001965/00a3f", want: importRequest{SymID: "000120001965", DevID: "00A3F"}},
		{name: "four character devid", value: "000120001965/0A3F", want: importRequest{SymID: "000120001965", DevID: "0A3F"}},
		{name: "empty value", value: "", wantErr: true},
		{name: "no separator", value: "invalid-format", wantErr: true},
		{name: "too many separators", value: "000120001965/00A3F/extra", wantErr: true},
		{name: "empty symid", value: "/00A3F", wantErr: true},
		{name: "symid not 12 digits", value: "1965/00A3F", wantErr: true},
		{name: "empty devid", value: "000120001965/", wantErr: true},
		{name: "non hex devid", value: "000120001965/00ZZZ", wantErr: true},
		{name: "devid too long", value: "000120001965/00A3F1", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseImportAnnotation(tc.value)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestImportAnnotationFromPVC(t *testing.T) {
	const ns, name = "migration", "import-pvc-001"
	params := map[string]string{
		CSIPersistentVolumeClaimName: name,
		CSIPVCNamespace:              ns,
	}
	newPVC := func(annotations map[string]string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Annotations: annotations},
		}
	}

	t.Run("annotation present returns its value", func(t *testing.T) {
		client := fake.NewSimpleClientset(newPVC(map[string]string{importVolumeNameAnnotation: "000120001965/00A3F"}))
		value, present, err := importAnnotationFromPVC(context.Background(), client, params)
		require.NoError(t, err)
		assert.True(t, present)
		assert.Equal(t, "000120001965/00A3F", value)
	})

	t.Run("annotation present but empty is reported as present", func(t *testing.T) {
		client := fake.NewSimpleClientset(newPVC(map[string]string{importVolumeNameAnnotation: ""}))
		value, present, err := importAnnotationFromPVC(context.Background(), client, params)
		require.NoError(t, err)
		assert.True(t, present)
		assert.Empty(t, value)
	})

	t.Run("no annotation means no import", func(t *testing.T) {
		client := fake.NewSimpleClientset(newPVC(map[string]string{"other": "x"}))
		_, present, err := importAnnotationFromPVC(context.Background(), client, params)
		require.NoError(t, err)
		assert.False(t, present)
	})

	t.Run("PVC not found means no import", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		_, present, err := importAnnotationFromPVC(context.Background(), client, params)
		require.NoError(t, err)
		assert.False(t, present)
	})

	t.Run("lookup failure is an error and never falls through to provisioning", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		client.PrependReactor("get", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("apiserver unavailable")
		})
		_, err := importRequestFor(context.Background(), client, params)
		require.Error(t, err)
		assert.Equal(t, codes.Unavailable, status.Code(err))
	})

	t.Run("missing PVC name parameter means no lookup", func(t *testing.T) {
		client := fake.NewSimpleClientset(newPVC(map[string]string{importVolumeNameAnnotation: "000120001965/00A3F"}))
		_, present, err := importAnnotationFromPVC(context.Background(), client, map[string]string{CSIPVCNamespace: ns})
		require.NoError(t, err)
		assert.False(t, present)
	})

	t.Run("nil client degrades to no import", func(t *testing.T) {
		_, present, err := importAnnotationFromPVC(context.Background(), nil, params)
		require.NoError(t, err)
		assert.False(t, present)
	})
}

// T-1: the import annotation is absent from CreateVolumeRequest.Parameters (external-provisioner does
// not forward PVC annotations), so the driver must find the import by reading the PVC from the API.
func TestImportDetectedFromPVCNotRequestParameters(t *testing.T) {
	const name = "import-pvc-001"
	ns := adoptNS
	client := fake.NewSimpleClientset(&corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Annotations: map[string]string{importVolumeNameAnnotation: "000120001965/00A3F"}},
	})
	req := &csi.CreateVolumeRequest{
		Name: "csivol-t1",
		Parameters: map[string]string{
			SymmetrixIDParam:             "000120001965",
			CSIPersistentVolumeClaimName: name,
			CSIPVCNamespace:              ns,
		},
	}
	_, hasAnnotation := req.GetParameters()[importVolumeNameAnnotation]
	assert.False(t, hasAnnotation, "annotation must not be expected in request parameters")

	params := importTestParams()
	params[CSIPersistentVolumeClaimName] = name
	params[CSIPVCNamespace] = ns
	imp, err := importRequestFor(context.Background(), client, params)
	require.NoError(t, err)
	require.NotNil(t, imp, "driver must detect the import from the PVC even when parameters lack it")
	assert.Equal(t, "000120001965", imp.SymID)
	assert.Equal(t, "00A3F", imp.DevID)
}
