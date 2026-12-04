/*
 Copyright © 2021 Dell Inc. or its subsidiaries. All Rights Reserved.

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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dell/csi-powermax/v2/k8sutils"
	"github.com/dell/csmlog"
	"github.com/dell/gofsutil"
	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Variables set only for unit testing.
var (
	unitTestEmulateBlockDevice bool
	removeWithRetrySleepTime   = 2 * time.Second
)

// Device is a struct for holding details about a block device
type Device struct {
	FullPath string
	Name     string
	RealDev  string
}

// GetDevice returns a Device struct with info about the given device, or
// an error if it doesn't exist or is not a block device
func GetDevice(path string) (*Device, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		csmlog.Error("Could not lstat path: " + path)
		return nil, err
	}

	// eval any symlinks and make sure it points to a device
	d, err := filepath.EvalSymlinks(path)
	if err != nil {
		csmlog.Error("Could not evaluate symlinks path: " + path)
		return nil, err
	}

	// TODO does EvalSymlinks throw error if link is to non-
	// existent file? assuming so by masking error below
	ds, _ := os.Stat(d)
	dm := ds.Mode()
	if unitTestEmulateBlockDevice {
		// For unit testing only, emulate a block device on windows
		dm = dm | os.ModeDevice
	} else if dm&os.ModeDevice == 0 { // Execute only if not in unit test
		return nil, fmt.Errorf(
			"%s is not a block device", path,
		)
	}

	dev := &Device{
		Name:     fi.Name(),
		FullPath: path,
		RealDev:  strings.Replace(d, "\\", "/", -1),
	}
	csmlog.Debug(fmt.Sprintf("Device: %#v", dev))
	return dev, nil
}

// publishVolume uses the parameters in req to bindmount the underlying block
// device to the requested target path. A private mount is performed first
// within the given privDir directory.
// The req.TargetPath should be a path starting with "/" (except for unit testing).
//
// publishVolume handles both Mount and Block access types
func publishVolume(
	req *csi.NodePublishVolumeRequest,
	privDir, device string, reqID string,
	fsCfg *fsCheckConfig,
) error {
	id := req.GetVolumeId()

	target := req.GetTargetPath()
	if target == "" {
		return status.Error(codes.InvalidArgument,
			"Target Path is required")
	}

	ro := req.GetReadonly()

	volCap := req.GetVolumeCapability()
	if volCap == nil {
		return status.Error(codes.InvalidArgument,
			"Volume Capability is required")
	}

	// make sure device is valid
	sysDevice, err := GetDevice(device)
	if err != nil {
		return status.Errorf(codes.Internal,
			"error getting block device for volume: %s, err: %s",
			id, err.Error())
	}

	isBlock, mntVol, accMode, multiAccessFlag, err := validateVolumeCapability(volCap, ro)
	if err != nil {
		return err
	}

	// Make sure target is created. The spec says the driver is responsible
	// for creating the target, but Kubernetes generally creates the target.
	privTgt := getPrivateMountPoint(privDir, id)
	err = createTarget(target, isBlock)
	if err != nil {
		// Unmount and remove the private directory for the retry so clean start next time.
		// K8S probably removed part of the path.
		cleanupPrivateTarget(reqID, privTgt)
		return status.Error(codes.FailedPrecondition, fmt.Sprintf("Could not create %s: %s", target, err.Error()))
	}

	// Make sure privDir exists and is a directory
	if _, err := mkdir(privDir); err != nil {
		return err
	}

	// Handle block as a shortcut
	if isBlock {
		// BLOCK only ===================================================================================================
		mntFlags := mntVol.GetMountFlags()
		err = mountBlock(sysDevice, target, mntFlags, singleAccessMode(accMode))
		return err
	}

	// MOUNT only ===================================================================================================
	// Path to mount device to

	f := csmlog.Fields{
		"id":           id,
		"volumePath":   sysDevice.FullPath,
		"device":       sysDevice.RealDev,
		"CSIRequestID": reqID,
		"target":       target,
		"privateMount": privTgt,
	}
	ctx := context.WithValue(context.Background(), gofsutil.ContextKey("RequestID"), reqID)

	// Check if device is already mounted
	devMnts, err := getDevMounts(sysDevice)
	if err != nil {
		return status.Errorf(codes.Internal,
			"could not reliably determine existing mount status: %s",
			err.Error())
	}

	if len(devMnts) == 0 {
		// Device isn't mounted anywhere, do the private mount
		csmlog.WithFields(f).Debug("attempting mount to private area")

		// Make sure private mount point exists
		var created bool
		created, err = mkdir(privTgt)
		if err != nil {
			return status.Errorf(codes.Internal,
				"Unable to create private mount point: %s",
				err.Error())
		}

		alreadyMounted := false
		if !created {
			csmlog.WithFields(f).Debug("private mount target already exists")

			// The place where our device is supposed to be mounted
			// already exists, but we also know that our device is not mounted anywhere
			// Either something didn't clean up correctly, or something else is mounted
			// If the private mount is not in use, it's okay to re-use it. But make sure
			// it's not in use first

			mnts, err := gofsutil.GetMounts(ctx)
			if err != nil {
				return status.Errorf(codes.Internal,
					"could not reliably determine existing mount status: %s",
					err.Error())
			}
			if len(mnts) == 0 {
				return status.Errorf(codes.Unavailable, "volume %s not published to node", id)
			}
			for _, m := range mnts {
				// This used to fail if m.Path==privTgt, but this will not work for
				// idempotent retries and must be avoided.
				if m.Path == privTgt {
					csmlog.Debug(fmt.Sprintf("MOUNT: %#v", m))
					resolvedMountDevice := evalSymlinks(m.Device)
					if resolvedMountDevice != sysDevice.RealDev {
						// Check if the old device still exists before hard-failing
						// This handles stale mounts from disconnected devices
						_, statErr := os.Stat(resolvedMountDevice)
						if statErr != nil && os.IsNotExist(statErr) {
							// Device doesn't exist (ENOENT) - it's a stale mount
							// Clean it up and proceed
							csmlog.Infof("Detected stale mount from disconnected device %s, cleaning up", resolvedMountDevice)
							if err := gofsutil.Unmount(ctx, privTgt); err != nil {
								csmlog.Warnf("Unmount of stale mount %s failed: %s", privTgt, err.Error())
							}
							// After cleanup, don't set alreadyMounted - let the normal mount flow proceed
						} else {
							// Device exists or other stat error - this is a real conflict
							return status.Errorf(codes.FailedPrecondition, "Private mount point: %s mounted by different device: %s", privTgt, resolvedMountDevice)
						}
					} else {
						alreadyMounted = true
					}
				}
			}
		}

		if !alreadyMounted {
			fs := mntVol.GetFsType()
			mntFlags := mntVol.GetMountFlags()
			// Add nouuid for XFS to prevent UUID conflicts when mounting
			// cloned volumes or snapshots with identical filesystem UUIDs
			if fs == "xfs" {
				mntFlags = append(mntFlags, "nouuid")
			}
			xfsFormatVersion := req.GetVolumeContext()[KeyXFSFormatVersion]
			pvName := parsePVNameFromTargetPath(target)
			var k8sUtils k8sutils.UtilsInterface
			if fsCfg != nil {
				k8sUtils = fsCfg.k8sUtils
			}
			// Perform FS check on the unmounted device before mounting
			if err := performFSCheck(ctx, sysDevice, fsCfg, accMode, id, target); err != nil {
				cleanupPrivateTarget(reqID, privTgt)
				return err
			}
			if err := handlePrivFSMount(
				ctx, accMode, sysDevice, mntFlags, fs, privTgt, xfsFormatVersion, id, pvName, k8sUtils,
			); err != nil {
				// K8S may have removed the desired mount point. Clean up the private target.
				cleanupPrivateTarget(reqID, privTgt)
				return err
			}
		}

	} else {
		// Device is already mounted. Need to ensure that it is already
		// mounted to the expected private mount, with correct rw/ro perms
		mounted := false
		csmlog.Infof("A devMnts: %#v", devMnts)
		for _, m := range devMnts {
			if m.Path == target {
				csmlog.Infof("mount %#v already mounted to requested target %s", m, target)
				mounted = true
			}
			if m.Path == privTgt {
				mounted = true
				rwo := multiAccessFlag
				if ro {
					rwo = "ro"
				}
				if rwo == "" || contains(m.Opts, rwo) {
					csmlog.WithFields(f).Debug(
						"private mount already in place",
					)
					break
				}
				csmlog.WithFields(f).Infof("mount %#v rwo %s", m, rwo)
				return status.Error(codes.InvalidArgument,
					"access mode conflicts with existing mounts")
			}
		}
		if !mounted {
			return status.Error(codes.Internal,
				"device already in use and mounted elsewhere")
		}
	}

	// Private mount in place, now bind mount to target path
	// First check we're not already mounted
	targetMnts, err := getPathMounts(target)
	if err != nil {
		return status.Errorf(codes.Internal,
			"could not reliably determine existing mount status: %s",
			err.Error())
	}

	// If mounts already existed for this device, check if mount to
	// target path was already there, and if so is correct device and characteristics
	if len(targetMnts) > 0 {
		for _, m := range targetMnts {
			csmlog.Infof("pathMnt: %#v", m)
			if m.Device == sysDevice.RealDev || m.Device == sysDevice.FullPath || m.Source == privTgt {
				// volume already published to target
				// if mount options look good, do nothing
				rwo := multiAccessFlag
				if ro {
					rwo = "ro"
				}
				if rwo != "" && !contains(m.Opts, rwo) {
					csmlog.WithFields(f).Infof("mount %#v rwo %s", m, rwo)
					return status.Error(codes.Internal, "volume previously published with different mount options")

				}
				// Existing mount satisfies request
				csmlog.WithFields(f).Info("volume already published to target")
				return nil
			}
			return status.Error(codes.AlreadyExists, "target already has a conflicting mount")
		}
	}

	// Recheck that target is created. k8s has this awful habit of deleting the target if it times out the request.
	// This will narrow the window.
	err = createTarget(target, isBlock)
	if err != nil {
		// Unmount and remove the private directory for the retry so clean start next time.
		// K8S probably removed part of the path.
		cleanupPrivateTarget(reqID, privTgt)
		return status.Error(codes.FailedPrecondition, fmt.Sprintf("Could not create %s: %s", target, err.Error()))
	}
	var mntFlags []string
	mntFlags = make([]string, 0)
	mntFlags = mntVol.GetMountFlags()
	// Add nouuid for XFS to prevent UUID conflicts when mounting
	// cloned volumes or snapshots with identical filesystem UUIDs
	if mntVol.FsType == "xfs" {
		mntFlags = append(mntFlags, "nouuid")
	}
	if ro || accMode.GetMode() == csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY {
		mntFlags = append(mntFlags, "ro")
	}
	if err := gofsutil.BindMount(ctx, privTgt, target, mntFlags...); err != nil {
		// Unmount and remove the private directory for the retry so clean start next time.
		// K8S probably removed part of the path.
		cleanupPrivateTarget(reqID, privTgt)
		return status.Errorf(codes.Internal,
			"error publish volume to target path: %s",
			err.Error())
	}

	return nil
}

// cleanupPrivateTarget unmounts and removes the private directory for the retry so clean start next time.
func cleanupPrivateTarget(reqID, privTgt string) {
	fields := map[string]interface{}{
		"CSIRequestID": reqID,
		"privTgt":      privTgt,
	}
	csmlog.WithFields(fields).Info("Cleaning up private target")
	if privErr := gofsutil.Unmount(context.Background(), privTgt); privErr != nil {
		csmlog.WithFields(fields).Errorf("Error unmounting privTgt %s: %s", privTgt, privErr)
	}
	if privErr := removeWithRetry(privTgt); privErr != nil {
		csmlog.WithFields(fields).Errorf("Error removing privTgt %s: %s", privTgt, privErr)
	}
}

// mountBlock bind mounts the device to the required target
func mountBlock(device *Device, target string, mntFlags []string, singleAccess bool) error {
	csmlog.Infof("mountBlock called device %#v target %s mntFlags %#v", device, target, mntFlags)
	// Check to see if already mounted
	mnts, err := getDevMounts(device)
	if err != nil {
		return status.Errorf(codes.Internal, "Could not getDevMounts for: %s", device.RealDev)
	}
	for _, mnt := range mnts {
		if mnt.Path == target {
			csmlog.Info("Block volume target is already mounted")
			return nil
		} else if singleAccess {
			return status.Error(codes.InvalidArgument, "Access mode conflicts with existing mounts")
		}
	}
	err = createTarget(target, true)
	if err != nil {
		return status.Error(codes.FailedPrecondition, fmt.Sprintf("Could not create %s: %s", target, err.Error()))
	}
	err = gofsutil.BindMount(context.Background(), device.RealDev, target, mntFlags...)
	if err != nil {
		return status.Errorf(codes.Internal, "error bind mounting to target path: %s", target)
	}
	return nil
}

func handlePrivFSMount(
	ctx context.Context,
	accMode *csi.VolumeCapability_AccessMode,
	sysDevice *Device,
	mntFlags []string,
	fs, privTgt, xfsFormatVersion, volumeID, pvName string,
	k8sUtils k8sutils.UtilsInterface,
) error {
	// Invoke the formats with a No Discard option to reduce formatting time
	formatCtx := context.WithValue(ctx, gofsutil.ContextKey(gofsutil.NoDiscard), gofsutil.NoDiscard)

	// If read-only access mode, we don't allow formatting
	if accMode.GetMode() == csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY {
		mntFlags = append(mntFlags, "ro")
		if err := gofsutil.Mount(ctx, sysDevice.FullPath, privTgt, fs, mntFlags...); err != nil {
			return status.Errorf(codes.Internal, "error performing private mount: %s", err.Error())
		}
		return nil
	} else if (accMode.GetMode() == csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER) ||
		(accMode.GetMode() == csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER) ||
		(accMode.GetMode() == csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER) {
		if strings.EqualFold(fs, "xfs") {
			mntFlags = addPowerMaxXFSFormatOption(mntFlags, xfsFormatVersion)
		}
		result, err := gofsutil.FormatAndMountWithResult(formatCtx, sysDevice.FullPath, privTgt, fs, mntFlags...)
		if err != nil {
			if strings.EqualFold(fs, "xfs") {
				return mapAndEmitPowerMaxXFSFormatError(ctx, k8sUtils, pvName, volumeID, err)
			}
			return status.Errorf(codes.Internal, "error performing private mount: %s", err.Error())
		}
		if strings.EqualFold(fs, "xfs") && result != nil && result.Warning != nil {
			emitPowerMaxXFSWarning(
				ctx,
				k8sUtils,
				pvName,
				volumeID,
				"XFSv4Deprecated",
				fmt.Sprintf(
					"XFS V4 deprecation: volume %s was created in V4 format (%s:v4); V4 is deprecated; remove the setting to use V5",
					volumeID,
					KeyXFSFormatVersion,
				),
			)
		}
		return nil
	}
	return status.Error(codes.Internal, "Invalid access mode")
}

func getPrivateMountPoint(privDir string, name string) string {
	return fmt.Sprintf("%s/%s", privDir, name)
}

func podMountPathSuffix(path string) string {
	cleanPath := filepath.Clean(filepath.ToSlash(path))
	if idx := strings.Index(cleanPath, "/pods/"); idx >= 0 {
		return cleanPath[idx:]
	}
	return ""
}

func privateMountPathSuffix(path string) string {
	cleanPath := filepath.Clean(filepath.ToSlash(path))
	if idx := strings.Index(cleanPath, "/plugins/"); idx >= 0 {
		return cleanPath[idx:]
	}
	return ""
}

func isPrivateMountVariant(path, privTgt string) bool {
	cleanPath := filepath.Clean(filepath.ToSlash(path))
	cleanPrivTgt := filepath.Clean(filepath.ToSlash(privTgt))

	if cleanPath == cleanPrivTgt || cleanPath == filepath.Clean("/noderoot"+cleanPrivTgt) {
		return true
	}

	privSuffix := privateMountPathSuffix(cleanPrivTgt)
	if privSuffix == "" {
		return false
	}

	pathSuffix := privateMountPathSuffix(cleanPath)
	return pathSuffix != "" && pathSuffix == privSuffix
}

func isRequestedTargetMountVariant(path, target string) bool {
	cleanPath := filepath.Clean(filepath.ToSlash(path))
	cleanTarget := filepath.Clean(filepath.ToSlash(target))

	if cleanPath == cleanTarget || cleanPath == filepath.Clean("/noderoot"+cleanTarget) {
		return true
	}

	targetSuffix := podMountPathSuffix(cleanTarget)
	if targetSuffix == "" {
		return false
	}

	pathSuffix := podMountPathSuffix(cleanPath)
	return pathSuffix != "" && pathSuffix == targetSuffix
}

func contains(list []string, item string) bool {
	for _, x := range list {
		if x == item {
			return true
		}
	}
	return false
}

// mkfile creates a file specified by the path if needed.
// return pair is a bool flag of whether file was created, and an error
func mkfile(path string) (bool, error) {
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			file, err := os.OpenFile(path, os.O_CREATE, 0o600) // #nosec G304
			if err != nil {
				csmlog.Errorf("Unable to create file: %s with error: %s", path, err.Error())
			} else {
				file.Close() // #nosec G20
				csmlog.Debugf("created file: %s", path)
				return true, nil
			}
		} else {
			csmlog.Errorf("Unable to create file: %s  error: %s", path, err.Error())
		}
		return false, err
	}
	if st.IsDir() {
		return false, fmt.Errorf("existing path is a directory")
	}
	return false, nil
}

// mkdir creates the directory specified by path if needed.
// return pair is a bool flag of whether dir was created, and an error
func mkdir(path string) (bool, error) {
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			if err := os.Mkdir(path, 0o750); err != nil {
				csmlog.Errorf("Unable to create directory: %s with error: %s", path, err.Error())
			} else {
				csmlog.Debugf("created directory: %s", path)
				return true, nil
			}
		} else {
			csmlog.Errorf("Unable to create directory: %s  error: %s", path, err.Error())
		}
		return false, err
	}
	if !st.IsDir() {
		return false, fmt.Errorf("existing path is not a directory")
	}
	return false, nil
}

// unpublishVolume removes the bind mount to the target path, and also removes
// the mount to the private mount directory if the volume is no longer in use.
// It determines this by checking to see if the volume is mounted anywhere else
// other than the private mount.
// The req.TargetPath should be a path starting with "/" (except for unit testing).
func unpublishVolume(
	req *csi.NodeUnpublishVolumeRequest,
	privDir, device string, reqID string,
) (bool, error) {
	lastUnmounted := false

	ctx := context.Background()
	id := req.GetVolumeId()

	target := req.GetTargetPath()
	if target == "" {
		return lastUnmounted, status.Error(codes.InvalidArgument,
			"target path required")
	}

	// make sure device is valid
	sysDevice, err := GetDevice(device)
	if err != nil {
		// This error needs to be idempotent since device was not found
		return true, nil
	}

	// Path to mount device to
	privTgt := getPrivateMountPoint(privDir, id)

	f := csmlog.Fields{
		"device":       sysDevice.RealDev,
		"privTgt":      privTgt,
		"CSIRequestID": reqID,
		"target":       target,
	}

	mnts, err := gofsutil.GetMounts(ctx)
	if err != nil {
		return lastUnmounted, status.Errorf(codes.Internal,
			"could not reliably determine existing mount status: %s",
			err.Error())
	}

	var tgtMnt []string
	privMnt := false
	for _, m := range mnts {
		// Added check for sysDevice.FullPath as that is used by multipath mapper
		if m.Source == sysDevice.RealDev || m.Device == sysDevice.RealDev || m.Device == sysDevice.FullPath {
			if isPrivateMountVariant(m.Path, privTgt) {
				privMnt = true
			} else if isRequestedTargetMountVariant(m.Path, target) {
				tgtMnt = append(tgtMnt, m.Path)
			}
		}
	}

	for _, t := range tgtMnt {
		csmlog.WithFields(f).Debugf("Unmounting %s", t)
		if err := gofsutil.Unmount(ctx, t); err != nil {
			return lastUnmounted, status.Errorf(codes.Internal,
				"Error unmounting target: %s", err.Error())
		}
	}

	if privMnt {
		csmlog.WithFields(f).Debug(fmt.Sprintf("Unmounting %s", privTgt))
		if lastUnmounted, err = unmountPrivMount(ctx, sysDevice, privTgt); err != nil {
			return lastUnmounted, status.Errorf(codes.Internal,
				"Error unmounting private mount: %s", err.Error())
		}
	} else {
		mnts, err := getDevMounts(sysDevice)
		if err == nil && len(mnts) == 0 {
			csmlog.Info("No private mount or remaining mounts device: " + sysDevice.Name)
			lastUnmounted = true
		}
	}

	return lastUnmounted, nil
}

func unmountPrivMount(
	ctx context.Context,
	dev *Device,
	target string,
) (bool, error) {
	mnts, err := getDevMounts(dev)
	if err != nil {
		return false, err
	}

	// Handle no private mount (which is odd because we had one to call here)
	// It implies deleting the target mount also cleaned up the private mount
	if len(mnts) == 0 {
		csmlog.WithContext(ctx).Info("No private mounts for device: " + dev.RealDev)
		err := removeWithRetry(target)
		if err != nil {
			csmlog.WithContext(ctx).Error("error removing private mount target: " + err.Error())
		}
		return true, nil
	}

	privTgtDup := filepath.Join("/noderoot", target)

	// In bind mount environments the same private mount appears under multiple
	// kubelet root paths (e.g., /var/lib/kubelet, /data/kubelet). Identify all
	// private mount variants vs real consumer mounts from other pods.
	hasOtherMounts := false
	for _, m := range mnts {
		if m.Path != "" && !isPrivateMountVariant(m.Path, target) {
			hasOtherMounts = true
			break
		}
	}

	if !hasOtherMounts {
		// In bind mount environments, kernel mount propagation is asynchronous.
		// Use exponential backoff to wait for propagation to complete before giving up.
		maxRetries := 10
		backoff := 50 * time.Millisecond

		for retry := 0; retry < maxRetries; retry++ {
			hasOtherMounts = false
			for _, m := range mnts {
				if m.Path != "" && !isPrivateMountVariant(m.Path, target) {
					hasOtherMounts = true
					break
				}
			}
			if hasOtherMounts {
				csmlog.WithContext(ctx).Debugf("Detected non-private mounts while unmounting %s; skipping private mount cleanup", target)
				break
			}

			allUnmounted := true

			for i, m := range mnts {
				if m.Path != "" && isPrivateMountVariant(m.Path, target) {
					if err := gofsutil.Unmount(ctx, m.Path); err != nil {
						if m.Path == target || m.Path == privTgtDup {
							// Critical path unmount failed - mark for retry
							allUnmounted = false
							if retry == maxRetries-1 {
								// Last retry - return error
								return false, err
							}
							csmlog.WithContext(ctx).Infof("Unmount of %s failed (retry %d/%d): %s", m.Path, retry+1, maxRetries, err.Error())
						} else {
							// Non-critical path unmount failed - log but continue
							csmlog.WithContext(ctx).Infof("Unmount of %s: %s", m.Path, err.Error())
						}
					} else {
						mnts[i].Path = ""
					}
				}
			}

			// If all unmounted successfully, break out of retry loop
			if allUnmounted {
				csmlog.WithContext(ctx).Debugf("All mounts unmounted successfully after %d retries", retry+1)
				break
			}

			// Wait for kernel mount propagation with exponential backoff
			if retry < maxRetries-1 {
				time.Sleep(backoff)
				// Refresh mount table to get current state
				mnts, err = getDevMounts(dev)
				if err != nil {
					csmlog.WithContext(ctx).Warnf("Failed to refresh mount table during retry: %s", err.Error())
				}
				// Exponential backoff: 50ms, 100ms, 200ms, 400ms, 800ms (max)
				if backoff < 800*time.Millisecond {
					backoff *= 2
				}
			}
		}

		csmlog.WithContext(ctx).Debugf("Removing directory: %s", target)
		err := removeWithRetry(target)
		if err != nil {
			csmlog.WithContext(ctx).Error("error removing private mount target: " + err.Error())
		}
	}

	lastUnmounted := true
	for _, m := range mnts {
		if m.Path != "" {
			lastUnmounted = false
			csmlog.WithContext(ctx).Debug(fmt.Sprintf("remaining dev mount: %#v", m))
		}
	}

	return lastUnmounted, nil
}

// getDevMounts gets all the mounts associated with a particular device
func getDevMounts(sysDevice *Device) ([]gofsutil.Info, error) {
	ctx := context.Background()
	devMnts := make([]gofsutil.Info, 0)

	mnts, err := gofsutil.GetMounts(ctx)
	if err != nil {
		return devMnts, err
	}
	for _, m := range mnts {
		if m.Device == sysDevice.RealDev || m.Device == sysDevice.FullPath || (m.Device == "devtmpfs" && m.Source == sysDevice.RealDev) {
			devMnts = append(devMnts, m)
		}
	}
	return devMnts, nil
}

// getPathMounts finds all the mounts for a given path.
func getPathMounts(path string) ([]gofsutil.Info, error) {
	ctx := context.Background()
	devMnts := make([]gofsutil.Info, 0)

	mnts, err := gofsutil.GetMounts(ctx)
	if err != nil {
		return devMnts, err
	}
	for _, m := range mnts {
		if m.Path == path {
			devMnts = append(devMnts, m)
		}
	}
	return devMnts, nil
}

// removeWithRetry removes a file/directory, if it exists, with a retry.
// An error returned if it cannot be removed.
// No error is returned if it is not present.
func removeWithRetry(target string) error {
	var err error
	for i := 0; i < 3; i++ {
		err = os.Remove(target)
		if err != nil && !os.IsNotExist(err) {
			time.Sleep(removeWithRetrySleepTime)
		} else {
			err = nil
			break
		}
	}
	return err
}

// Evaulate symlinks to a resolution. In case of an error,
// logs the error but returns the original path.
func evalSymlinks(path string) string {
	// eval any symlinks and make sure it points to a device
	d, err := filepath.EvalSymlinks(path)
	if err != nil {
		csmlog.Error("Could not evaluate symlinks for path: " + path)
		return path
	}
	return d
}

func createTarget(target string, isBlock bool) error {
	var err error
	// Make sure target is created. The spec says the driver is responsible
	// for creating the target, but Kubernetes generallly creates the target.
	if isBlock {
		_, err = mkfile(target)
		if err != nil {
			return status.Error(codes.FailedPrecondition, fmt.Sprintf("Could not create %s: %s", target, err.Error()))
		}
	} else {
		_, err = mkdir(target)
		if err != nil {
			return status.Error(codes.FailedPrecondition, fmt.Sprintf("Could not create %s: %s", target, err.Error()))
		}
	}
	return nil
}

// Given a volume capability, validates it and returns:
// boolean isBlock -- the capability is for a block device
// csi.VolumeCapability_MountVolume - contains FsType and MountFlags
// csi.VolumeCapability_AccessMode accMode gives the access mode
// string multiAccessFlag - "rw" or "ro" or "" as appropriate
// error
func validateVolumeCapability(volCap *csi.VolumeCapability, _ bool) (bool, *csi.VolumeCapability_MountVolume, *csi.VolumeCapability_AccessMode, string, error) {
	var mntVol *csi.VolumeCapability_MountVolume
	isBlock := false
	isMount := false
	multiAccessFlag := ""
	accMode := volCap.GetAccessMode()
	if accMode == nil {
		return false, mntVol, nil, "", status.Error(codes.InvalidArgument, "Volume Access Mode is required")
	}
	if blockVol := volCap.GetBlock(); blockVol != nil {
		isBlock = true
		switch accMode.GetMode() {
		case csi.VolumeCapability_AccessMode_UNKNOWN:
			return true, mntVol, accMode, "", status.Error(codes.InvalidArgument, "Unknown Access Mode")
		case csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER:
		case csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY:
		case csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY:
			multiAccessFlag = "ro"
		case csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER:
		case csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER:
			multiAccessFlag = "rw"
		}
	}
	mntVol = volCap.GetMount()
	if mntVol != nil {
		isMount = true
		switch accMode.GetMode() {
		case csi.VolumeCapability_AccessMode_UNKNOWN:
			return false, mntVol, accMode, "", status.Error(codes.InvalidArgument, "Unknown Access Mode")
		case csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER:
		case csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY:
		case csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY:
			multiAccessFlag = "ro"
		case csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER:
		case csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER:
			return false, mntVol, accMode, "", status.Error(codes.AlreadyExists, "Mount volumes do not support AccessMode MULTI_NODE_MULTI_WRITER")
		}
	}

	if !isBlock && !isMount {
		return false, mntVol, accMode, "", status.Error(codes.InvalidArgument, "Volume Access Type is required")
	}
	return isBlock, mntVol, accMode, multiAccessFlag, nil
}

// singleAccessMode returns true if only a single access is allowed SINGLE_NODE_WRITER, SINGLE_NODE_SINGLE_WRITER,
// SINGLE_NODE_MULTI_WRITER or SINGLE_NODE_READER_ONLY
func singleAccessMode(accMode *csi.VolumeCapability_AccessMode) bool {
	switch accMode.GetMode() {
	case csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER:
		return true
	case csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY:
		return true
	}
	return false
}
