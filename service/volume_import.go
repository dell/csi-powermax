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
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/dell/csmlog"
	pmax "github.com/dell/gopowermax/v2"
	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
)

// importVolumeNameAnnotation is the PVC annotation that requests creating the volume as a
// clone of an existing PowerMax device.
const importVolumeNameAnnotation = "import.storage.dell.com/volumeName"

const (
	importEnabledParam             = "importEnabled"
	importAllowedNamespacesParam   = "importAllowedNamespaces"
	importSourceStorageGroupsParam = "importSourceStorageGroups"
	importSourceVolumeName         = "import-source"
)

var (
	importSymIDPattern = regexp.MustCompile(`^[0-9]{12}$`)
	importDevIDPattern = regexp.MustCompile(`^[0-9A-Fa-f]{4,5}$`)
)

// importRequest identifies the existing device to clone.
type importRequest struct {
	SymID string
	DevID string
}

// importCloneError marks a failure in the clone step (array reads or the creator) so it is reported as
// VolumeImportFailed. It keeps the wrapped gRPC status, so the returned code is unchanged.
type importCloneError struct{ err error }

func (e importCloneError) Error() string              { return e.err.Error() }
func (e importCloneError) Unwrap() error              { return e.err }
func (e importCloneError) GRPCStatus() *status.Status { return status.Convert(e.err) }

// parseImportAnnotation parses a "<symid>/<devid>" annotation value.
func parseImportAnnotation(value string) (importRequest, error) {
	symID, devID, ok := strings.Cut(value, "/")
	if !ok || !importSymIDPattern.MatchString(symID) || !importDevIDPattern.MatchString(devID) {
		return importRequest{}, fmt.Errorf("could not parse annotation value '%s', expected '<symmetrix-id>/<device-id>' (e.g. '000120001965/00A3F')", value)
	}
	return importRequest{SymID: symID, DevID: strings.ToUpper(devID)}, nil
}

// importRequestFor resolves an import request from the PVC annotation and runs the
// request checks in ER order. It returns nil when no import was requested.
func importRequestFor(ctx context.Context, client kubernetes.Interface, params map[string]string) (*importRequest, error) {
	value, present, err := importAnnotationFromPVC(ctx, client, params)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "Volume import could not be evaluated: %v", err)
	}
	if !present {
		return nil, nil
	}
	if value == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume import failed: annotation value is empty. Expected format: '<symmetrix-id>/<device-id>' (e.g., '000120001965/00A3F').")
	}
	imp, err := parseImportAnnotation(value)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Volume import failed: %v", err)
	}
	if params[SymmetrixIDParam] == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume import failed: the StorageClass must set SYMID for import")
	}
	if params[SymmetrixIDParam] != imp.SymID {
		return nil, status.Errorf(codes.InvalidArgument, "Volume import failed: annotation references Symmetrix '%s' but StorageClass targets '%s'.", imp.SymID, params[SymmetrixIDParam])
	}
	if err := importAuthorize(params); err != nil {
		return nil, err
	}
	if params[StoragePoolParam] == "" || params[ServiceLevelParam] == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume import failed: the StorageClass must set SRP and ServiceLevel for import")
	}
	return &imp, nil
}

// importAuthorize enforces FR-7.1 and FR-7.2. It runs before any device lookup.
func importAuthorize(params map[string]string) error {
	if params[importEnabledParam] != "true" {
		return status.Error(codes.PermissionDenied, "Volume import rejected: StorageClass does not have import enabled. Import requires a StorageClass with importEnabled set to true.")
	}
	ns := params[CSIPVCNamespace]
	if ns == "" || !slices.Contains(splitList(params[importAllowedNamespacesParam]), ns) {
		return status.Errorf(codes.PermissionDenied, "Volume import rejected: namespace '%s' is not permitted to import volumes with this StorageClass.", ns)
	}
	return nil
}

// importSourceAuthorize enforces FR-7.3: the device must be a member of one of the
// StorageClass's approved import source Storage Groups.
func importSourceAuthorize(params map[string]string, symID, devID string, deviceSGs []string) error {
	approved := splitList(params[importSourceStorageGroupsParam])
	if len(approved) == 0 {
		return status.Error(codes.PermissionDenied, "Volume import rejected: StorageClass does not set importSourceStorageGroups.")
	}
	for _, sg := range deviceSGs {
		if slices.Contains(approved, sg) {
			return nil
		}
	}
	return status.Errorf(codes.PermissionDenied, "Volume import rejected: device '%s' on Symmetrix '%s' is not a member of an approved import source Storage Group. Approved: [%s].", devID, symID, strings.Join(approved, ", "))
}

// validateImportDevice applies the FR-2 eligibility matrix to the source device.
// It is pure: the caller supplies the device records read from the array.
func validateImportDevice(symID, devID string, hdr *types.VolumeHeader, vol *types.Volume) error {
	reject := func(msg string, args ...any) error {
		return status.Errorf(codes.FailedPrecondition, "Volume import rejected: device '%s' on Symmetrix '%s' %s", devID, symID, fmt.Sprintf(msg, args...))
	}
	switch {
	case hdr.CKD:
		return reject("is a CKD (mainframe) device. Only FBA block devices are supported for import.")
	case !hdr.FBA:
		return reject("is not an FBA block device. Only FBA block devices are supported for import.")
	case hdr.VVol:
		return reject("is a VVol device. VVol import is not supported; use the XCOPY offload path for VVol-backed disks.")
	case hdr.BCV || hdr.Private || hdr.DataDev || hdr.SystemResource:
		return reject("is a system or internal device (private) and cannot be imported.")
	case hdr.Encapsulated:
		return reject("is an externally encapsulated device. Clone semantics for encapsulated devices are undefined and import is not supported.")
	case hdr.MobilityID:
		return reject("is a Mobility ID device. Mobility ID devices are not supported for import.")
	case strings.HasPrefix(vol.VolumeIdentifier, "csi-"):
		return reject("is already managed by Kubernetes (VolumeIdentifier: '%s'). Import is only supported for unmanaged devices.", vol.VolumeIdentifier)
	case len(vol.RDFGroupIDList) > 0:
		return reject("is SRDF-protected (RDF group present). Importing replicated devices is not supported.")
	}
	return nil
}

// importAsClone validates the source device and rewrites the import request into a clone-from-volume
// request for it, so the 10.4 and legacy creators run their existing clone logic. The source
// device is only read.
func (s *service) importAsClone(ctx context.Context, req *csi.CreateVolumeRequest, imp importRequest, params map[string]string, pmaxClient pmax.Pmax) (*csi.CreateVolumeRequest, error) {
	pvcName, pvcNamespace := params[CSIPersistentVolumeClaimName], params[CSIPVCNamespace]
	if req.GetVolumeContentSource() != nil {
		return nil, status.Error(codes.InvalidArgument, "Volume import rejected: the PVC has both an import annotation and a dataSource; only one source is allowed.")
	}
	if params[path.Join(s.getReplicationPrefix(), RepEnabledParam)] == "true" {
		return nil, status.Error(codes.InvalidArgument, "Volume import rejected: import is not supported for a replicated StorageClass (isReplicationEnabled).")
	}
	s.emitImportEvent(pvcName, pvcNamespace, corev1.EventTypeNormal, "VolumeImportStarted", fmt.Sprintf("Volume import started: cloning device %s on Symmetrix %s", imp.DevID, imp.SymID))
	vol, err := pmaxClient.GetVolumeByID(ctx, imp.SymID, imp.DevID)
	if err != nil && isVolumeNotFound(err) {
		return nil, importCloneError{status.Errorf(codes.FailedPrecondition, "Volume import failed: device '%s' not found on Symmetrix '%s'. Verify the device exists and the annotation value is correct.", imp.DevID, imp.SymID)}
	}
	if err != nil {
		return nil, importCloneError{status.Errorf(codes.Unavailable, "Volume import failed: could not read device '%s' on Symmetrix '%s': %v", imp.DevID, imp.SymID, err)}
	}
	if err := importSourceAuthorize(params, imp.SymID, imp.DevID, vol.StorageGroupIDList); err != nil {
		return nil, err
	}
	for _, sg := range vol.StorageGroupIDList {
		if s.isBootLUNStorageGroup(imp.SymID, sg) {
			return nil, status.Errorf(codes.FailedPrecondition, "Volume import rejected: device '%s' on Symmetrix '%s' is in boot-LUN Storage Group '%s' and cannot be imported.", imp.DevID, imp.SymID, sg)
		}
	}
	priv, err := pmaxClient.GetPrivVolumeByID(ctx, imp.SymID, imp.DevID)
	if err != nil {
		return nil, importCloneError{status.Errorf(codes.Internal, "Volume import failed: could not read device '%s' on Symmetrix '%s': %v", imp.DevID, imp.SymID, err)}
	}
	if err := validateImportDevice(imp.SymID, imp.DevID, &priv.VolumeHeader, vol); err != nil {
		return nil, err
	}
	capacity := &csi.CapacityRange{RequiredBytes: req.GetCapacityRange().GetRequiredBytes(), LimitBytes: req.GetCapacityRange().GetLimitBytes()}
	if sourceBytes := int64(vol.CapacityCYL) * cylinderSizeInBytes; sourceBytes > capacity.RequiredBytes {
		if capacity.LimitBytes > 0 && sourceBytes > capacity.LimitBytes {
			return nil, status.Errorf(codes.OutOfRange, "Volume import rejected: device '%s' on Symmetrix '%s' is %d bytes, which exceeds the requested limit of %d bytes.", imp.DevID, imp.SymID, sourceBytes, capacity.LimitBytes)
		}
		capacity.RequiredBytes = sourceBytes
	}
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		"import_source_symid": imp.SymID,
		"import_source_devid": imp.DevID,
		"import_source_sg":    strings.Join(vol.StorageGroupIDList, ","),
		"import_mode":         "clone",
	}).Infof("importing device %s/%s as a clone", imp.SymID, imp.DevID)
	return &csi.CreateVolumeRequest{
		Name:                      req.GetName(),
		CapacityRange:             capacity,
		VolumeCapabilities:        req.GetVolumeCapabilities(),
		Parameters:                req.GetParameters(),
		Secrets:                   req.GetSecrets(),
		AccessibilityRequirements: req.GetAccessibilityRequirements(),
		VolumeContentSource: &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Volume{
			Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: s.createCSIVolumeID("", importSourceVolumeName, imp.SymID, imp.DevID)},
		}},
	}, nil
}

// emitImportResult posts the final import event on the PVC. It does nothing for a request that is not an import.
func (s *service) emitImportResult(imp *importRequest, params map[string]string, symID string, err error) {
	if imp == nil {
		return
	}
	pvcName, pvcNamespace := params[CSIPersistentVolumeClaimName], params[CSIPVCNamespace]
	if err != nil {
		eventType, reason := importEventFor(err)
		s.emitImportEvent(pvcName, pvcNamespace, eventType, reason, status.Convert(err).Message())
		return
	}
	s.emitImportEvent(pvcName, pvcNamespace, corev1.EventTypeNormal, "VolumeImportSucceeded", fmt.Sprintf("Volume imported successfully as a clone of device '%s' on Symmetrix '%s'. The source device is unchanged and remains mapped to its original host.", imp.DevID, symID))
}

// importEventFor maps an import error to the ER event type and reason. Only clone-step failures are
// VolumeImportFailed; every other rejection is VolumeImportValidationFailed.
func importEventFor(err error) (string, string) {
	var cloneErr importCloneError
	if errors.As(err, &cloneErr) {
		return corev1.EventTypeWarning, "VolumeImportFailed"
	}
	return corev1.EventTypeWarning, "VolumeImportValidationFailed"
}

// isVolumeNotFound reports whether an array lookup failed because the device does not exist.
func isVolumeNotFound(err error) bool {
	return types.IsNotFoundError(err) || strings.Contains(err.Error(), cannotBeFound) || strings.Contains(err.Error(), errorNotFound)
}

// emitImportEvent posts an event on the PVC named in the CSI parameters. The
// recorder is created on first use; events are best-effort.
func (s *service) emitImportEvent(pvcName, pvcNamespace, eventType, reason, msg string) {
	s.importRecorderOnce.Do(func() {
		s.importRecorder = newImportRecorder(s.kubeClient())
	})
	if s.importRecorder == nil || pvcName == "" {
		return
	}
	pvc := &corev1.PersistentVolumeClaim{
		TypeMeta:   metav1.TypeMeta{Kind: "PersistentVolumeClaim", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: pvcName, Namespace: pvcNamespace},
	}
	s.importRecorder.Event(pvc, eventType, reason, msg)
}

func newImportRecorder(client kubernetes.Interface) record.EventRecorder {
	if client == nil {
		return nil
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		csmlog.Warnf("import event recorder: scheme setup failed (%v); events will not be posted", err)
		return nil
	}
	bc := record.NewBroadcaster()
	bc.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: client.CoreV1().Events("")})
	return bc.NewRecorder(scheme, corev1.EventSource{Component: "csi-powermax-controller"})
}

func splitList(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func (s *service) kubeClient() kubernetes.Interface {
	if s.k8sUtils == nil {
		return nil
	}
	return s.k8sUtils.GetClient()
}

// importAnnotationFromPVC reads the import annotation from the PVC named in the
// CSI external-provisioner parameters. present is false when no import was
// requested. A PVC that does not exist or cannot be identified means no import;
// any other lookup failure is returned so that an import is never silently
// replaced by normal provisioning.
func importAnnotationFromPVC(ctx context.Context, client kubernetes.Interface, params map[string]string) (value string, present bool, err error) {
	name, namespace := params[CSIPersistentVolumeClaimName], params[CSIPVCNamespace]
	if client == nil || name == "" || namespace == "" {
		return "", false, nil
	}
	pvc, err := client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		csmlog.WithContext(ctx).Debugf("import: PVC %s/%s not found, provisioning normally", namespace, name)
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("could not read PVC %s/%s: %w", namespace, name, err)
	}
	value, present = pvc.Annotations[importVolumeNameAnnotation]
	return value, present, nil
}
