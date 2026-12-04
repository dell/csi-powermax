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
	"strings"

	"github.com/dell/csi-powermax/v2/k8sutils"
	"github.com/dell/csmlog"
	"github.com/dell/gofsutil"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
)

const (
	// KeyXFSFormatVersion is the StorageClass and VolumeContext key for an
	// explicit XFS on-disk format request.
	KeyXFSFormatVersion = "xfsFormatVersion"
)

func validatePowerMaxXFSFormatVersion(version string) error {
	switch version {
	case "", gofsutil.XFSFormatVersionV4, gofsutil.XFSFormatVersionV5:
		return nil
	default:
		return fmt.Errorf(
			"invalid %s %q: valid values are %q, %q, or empty",
			KeyXFSFormatVersion,
			version,
			gofsutil.XFSFormatVersionV4,
			gofsutil.XFSFormatVersionV5,
		)
	}
}

func addPowerMaxXFSFormatOption(options []string, version string) []string {
	if version == "" {
		return append([]string(nil), options...)
	}
	result := append([]string(nil), options...)
	return append(result, gofsutil.XFSFormatVersionPrefix+version)
}

func addPowerMaxXFSVersionToContext(volumeContext, params map[string]string) {
	if volumeContext == nil || params == nil {
		return
	}
	if version := params[KeyXFSFormatVersion]; version != "" {
		volumeContext[KeyXFSFormatVersion] = version
	}
}

func mapPowerMaxXFSFormatError(err error, volumeID string) error {
	if err == nil {
		return nil
	}

	switch {
	case errors.Is(err, gofsutil.ErrXFSv4Unsupported):
		return status.Errorf(
			codes.FailedPrecondition,
			"XFS V4 unsupported for volume %s: this node is V5-only; remove %s:v4 or migrate the volume",
			volumeID,
			KeyXFSFormatVersion,
		)
	case errors.Is(err, gofsutil.ErrXFSCapabilityUnknown):
		return status.Errorf(
			codes.FailedPrecondition,
			"XFS V4 support could not be determined for volume %s: no V4 volume was staged; remove %s:v4 or fix node capability detection: %v",
			volumeID,
			KeyXFSFormatVersion,
			err,
		)
	case errors.Is(err, gofsutil.ErrXFSv4FormatOptionRejected):
		return status.Errorf(
			codes.InvalidArgument,
			"XFS V4 format options rejected for volume %s: use %s:v4 instead: %v",
			volumeID,
			KeyXFSFormatVersion,
			err,
		)
	default:
		return status.Errorf(codes.Internal, "XFS format failed for volume %s: %v", volumeID, err)
	}
}

func mapAndEmitPowerMaxXFSFormatError(
	ctx context.Context,
	k8sUtils k8sutils.UtilsInterface,
	pvName, volumeID string,
	err error,
) error {
	mapped := mapPowerMaxXFSFormatError(err, volumeID)
	if errors.Is(err, gofsutil.ErrXFSv4Unsupported) ||
		errors.Is(err, gofsutil.ErrXFSCapabilityUnknown) {
		emitPowerMaxXFSWarning(
			ctx,
			k8sUtils,
			pvName,
			volumeID,
			"XFSv4Unsupported",
			status.Convert(mapped).Message(),
		)
	}
	return mapped
}

func validatePowerMaxExistingXFS(
	ctx context.Context,
	k8sUtils k8sutils.UtilsInterface,
	devicePath, filesystem, pvName, volumeID string,
) error {
	if !strings.EqualFold(filesystem, "xfs") {
		return nil
	}

	// Check whether the device is already formatted as XFS before reading its
	// superblock.  A brand-new (unformatted) device has no superblock — xfs_db
	// would fail with "unexpected SB magic number 0x00000000".  In that case
	// there is no existing V4 volume to validate; FormatAndMountWithResult will
	// format the device.
	existingFormat, err := gofsutil.GetDiskFormat(ctx, devicePath)
	if err != nil || !strings.EqualFold(existingFormat, "xfs") {
		// Cannot read format, unformatted, or non-XFS: nothing to validate.
		return nil
	}

	version, err := gofsutil.GetXFSFormatVersion(ctx, devicePath)
	if err != nil {
		return status.Errorf(
			codes.Internal,
			"could not determine XFS format for volume %s: %v",
			volumeID,
			err,
		)
	}
	if version != gofsutil.XFSFormatVersionV4 {
		return nil
	}

	capability, err := gofsutil.DetectNodeXFSCapability(ctx)
	if err != nil || capability == nil || !capability.SupportsV4 {
		if err == nil {
			err = gofsutil.ErrXFSv4Unsupported
		}
		if errors.Is(err, gofsutil.ErrXFSCapabilityUnknown) {
			message := fmt.Sprintf(
				"XFS V4 support could not be determined for volume %s: %v; no fsck or mount was attempted; remove %s:v4 or fix node capability detection",
				volumeID,
				err,
				KeyXFSFormatVersion,
			)
			emitPowerMaxXFSWarning(ctx, k8sUtils, pvName, volumeID, "XFSv4Unsupported", message)
			return status.Error(codes.FailedPrecondition, message)
		}
		message := fmt.Sprintf(
			"XFS V4 unsupported: volume %s uses V4, this node cannot safely mount it; remove %s:v4 or migrate the volume",
			volumeID,
			KeyXFSFormatVersion,
		)
		emitPowerMaxXFSWarning(ctx, k8sUtils, pvName, volumeID, "XFSv4Unsupported", message)
		return status.Error(codes.FailedPrecondition, message)
	}
	return nil
}

func emitPowerMaxXFSWarning(
	ctx context.Context,
	k8sUtils k8sutils.UtilsInterface,
	pvName, volumeID, reason, message string,
) {
	csmlog.WithFields(csmlog.Fields{
		"volumeID": volumeID,
		"pvName":   pvName,
		"reason":   reason,
	}).Warn(message)

	if k8sUtils == nil || pvName == "" {
		csmlog.Infof("PVC event unavailable for XFS warning on volume %s", volumeID)
		return
	}

	pvc, err := k8sUtils.GetPVCForVolume(ctx, pvName, volumeID)
	if err != nil || pvc == nil || pvc.Name == "" || pvc.Namespace == "" {
		if err != nil {
			csmlog.Warnf("could not resolve PVC for XFS warning on volume %s: %v", volumeID, err)
		}
		return
	}

	recorder := initEventRecorder()
	if recorder == nil {
		csmlog.Infof("event recorder unavailable for XFS warning on PVC %s/%s", pvc.Namespace, pvc.Name)
		return
	}
	recorder.Event(
		pvc,
		corev1.EventTypeWarning,
		reason,
		message,
	)
}
