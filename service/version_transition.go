/*
 *
 * Copyright © 2026 Dell Inc. or its subsidiaries. All Rights Reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *   http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 */

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/dell/csmlog"
	pmax "github.com/dell/gopowermax/v2"
	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
)

// Detection tiers reported in diagnostics (ER FR-6.1).
const (
	triggerErrorDriven    = "error-driven"
	triggerHeaderAssisted = "header-assisted"

	endpointEventReason = "EndpointBehaviorChanged"
	endpointEventSource = "csi-powermax-endpoint-monitor"
)

// versionMismatchError marks a failure of a 10.4.0.4+ private v1 Unisphere call
// that returned HTTP 404 because the active endpoint does not serve the route
// (Tier 1 trigger, ER FR-1.1). It keeps the gRPC status the caller would have
// returned anyway, so an unhandled mismatch is reported exactly as before.
type versionMismatchError struct {
	grpcErr error
	cause   error
}

func newVersionMismatchError(grpcErr, cause error) error {
	return &versionMismatchError{grpcErr: grpcErr, cause: cause}
}

func (e *versionMismatchError) Error() string { return e.grpcErr.Error() }

func (e *versionMismatchError) Unwrap() error { return e.cause }

// GRPCStatus lets status.FromError/status.Code see the original gRPC status.
func (e *versionMismatchError) GRPCStatus() *status.Status {
	s, _ := status.FromError(e.grpcErr)
	return s
}

// isRouteNotFoundError reports whether err is (or wraps) a gopowermax HTTP 404.
// Only the 10.4 creator and publisher may apply it, directly to the error of a
// private v1 call; ordinary resource lookups also use 404 for "not found".
func isRouteNotFoundError(err error) bool {
	var apiErr *types.Error
	return errors.As(err, &apiErr) && apiErr.HTTPStatusCode == http.StatusNotFound
}

// isVersionMismatchError reports whether err carries the explicit Tier 1
// marker set by the 10.4 creator or publisher. A bare 404 does not qualify.
func isVersionMismatchError(err error) bool {
	var mismatch *versionMismatchError
	return errors.As(err, &mismatch)
}

// refreshVersionAfterMismatch invalidates the cached version for symID and
// re-fetches it from the active endpoint. When the re-fetch fails it returns
// empty values so that backend selection falls back to the safe baseline.
func (s *service) refreshVersionAfterMismatch(ctx context.Context, symID string, pmaxClient pmax.Pmax, operation string) (string, int) {
	vc := s.getVersionCache()
	old, hadOld := vc.cachedVersion(symID, pmaxClient)
	if hadOld && old.Version != "" && !isVersionAtLeast(old.Version, minU4PBackendVersion) {
		csmlog.WithContext(ctx).Debugf("Cached version %q for array %s is already legacy-class; another request refreshed it, skipping invalidation for %s", old.Version, symID, operation)
		apiVersion, _ := strconv.Atoi(old.APIVersion)
		return old.Version, apiVersion
	}
	epoch := s.nextTransitionEpoch(symID)
	fields := transitionLogFields(symID, triggerErrorDriven, epoch)
	fields["http_status"] = http.StatusNotFound
	fields["operation"] = operation
	if hadOld {
		fields["old_version"] = old.Version
	}
	vc.invalidateForTransition(symID, pmaxClient, triggerErrorDriven, epoch)
	log := csmlog.WithContext(ctx).WithFields(fields)
	log.Infof("Possible version mismatch for array %s: %s 10.4 private API returned 404. Cache invalidated, re-checking the active endpoint version.", symID, operation)

	details, err := vc.getOrFetchVersionDetails(ctx, symID, pmaxClient)
	if err != nil {
		log.Warnf("Using safe baseline behavior for array '%s': version re-fetch failed (%s)", symID, describeRequestError(err))
		return "", 0
	}
	apiVersion := 0
	if details.APIVersion != "" {
		if apiVersion, err = strconv.Atoi(details.APIVersion); err != nil {
			log.Warnf("Could not parse refreshed API version %q for array %s: %v", details.APIVersion, symID, err)
			apiVersion = 0
		}
	}
	return details.Version, apiVersion
}

var creatorForFunc = creatorFor

// createVolumeOnSelectedPath creates the volume on the backend selected for the
// cached version and, on a Tier 1 version mismatch, refreshes the version and
// retries once on the legacy path.
func (s *service) createVolumeOnSelectedPath(ctx context.Context, req *csi.CreateVolumeRequest, pmaxClient pmax.Pmax, symmetrixID, reqID string, params map[string]string, symmIDFoundInAZ bool, version string, apiVersion int) (*csi.CreateVolumeResponse, error) {
	log := csmlog.WithContext(ctx)
	selectedPath, creator := creatorForFunc(s, pmaxClient, s.adminClient104, symmetrixID, reqID, params, symmIDFoundInAZ, version, apiVersion, req.GetVolumeCapabilities(), req.GetVolumeContentSource())
	if selectedPath != backendU4P104 {
		return creator.Create(ctx, req)
	}

	log.Infof("Attempting 10.4 CreateVolume path for array %s", symmetrixID)
	resp, err := creator.Create(ctx, req)
	if err == nil {
		return resp, nil
	}
	log.Errorf("10.4 CreateVolume failed for array %s: %v", symmetrixID, err)
	if !isVersionMismatchError(err) {
		return nil, err
	}

	newVersion, newAPIVersion := s.refreshVersionAfterMismatch(ctx, symmetrixID, pmaxClient, "CreateVolume")
	retryPath, retryCreator := creatorForFunc(s, pmaxClient, s.adminClient104, symmetrixID, reqID, params, symmIDFoundInAZ, newVersion, newAPIVersion, req.GetVolumeCapabilities(), req.GetVolumeContentSource())
	if retryPath != backendLegacy {
		log.Infof("Active endpoint version %q for array %s still selects the 10.4 path; not retrying CreateVolume", newVersion, symmetrixID)
		return nil, err
	}
	log.Infof("Retrying CreateVolume for array %s on the legacy path (version %q)", symmetrixID, newVersion)
	return retryCreator.Create(ctx, req)
}

var publisherForFunc = publisherFor

// publishOnSelectedPath publishes the volume on the backend selected for the
// cached version and, on a Tier 1 version mismatch, refreshes the version and
// retries once on the legacy path.
func (s *service) publishOnSelectedPath(ctx context.Context, req *csi.ControllerPublishVolumeRequest, pmaxClient pmax.Pmax, symID, devID, volID, volumeName, remoteSymID, remoteVolumeID, reqID, unisphereVersion string) (*csi.ControllerPublishVolumeResponse, error) {
	selectedPath, publisher := publisherForFunc(ctx, s, pmaxClient, s.adminClient104, symID, devID, volID, volumeName, remoteSymID, remoteVolumeID, reqID, unisphereVersion, req.GetVolumeCapability())
	resp, err := publisher.Publish(ctx, req)
	if err == nil || selectedPath != backendU4P104 || !isVersionMismatchError(err) {
		return resp, err
	}

	newVersion, _ := s.refreshVersionAfterMismatch(ctx, symID, pmaxClient, "ControllerPublishVolume")
	retryPath, retryPublisher := publisherForFunc(ctx, s, pmaxClient, s.adminClient104, symID, devID, volID, volumeName, remoteSymID, remoteVolumeID, reqID, newVersion, req.GetVolumeCapability())
	if retryPath != backendLegacy {
		csmlog.WithContext(ctx).Infof("Active endpoint version %q for array %s still selects the 10.4 path; not retrying ControllerPublishVolume", newVersion, symID)
		return nil, err
	}
	csmlog.WithContext(ctx).Infof("Retrying ControllerPublishVolume for array %s on the legacy path (version %q)", symID, newVersion)
	return retryPublisher.Publish(ctx, req)
}

// describeRequestError summarises a failed Unisphere request for diagnostics
// without echoing the raw error, which can contain request URLs.
func describeRequestError(err error) string {
	var apiErr *types.Error
	if errors.As(err, &apiErr) && apiErr.HTTPStatusCode != 0 {
		return fmt.Sprintf("HTTP %d", apiErr.HTTPStatusCode)
	}
	return "request failed"
}

// nextTransitionEpoch returns the next per-array endpoint transition counter.
func (s *service) nextTransitionEpoch(symID string) uint64 {
	s.transitionEpochMu.Lock()
	defer s.transitionEpochMu.Unlock()
	if s.transitionEpochs == nil {
		s.transitionEpochs = make(map[string]uint64)
	}
	s.transitionEpochs[symID]++
	return s.transitionEpochs[symID]
}

// transitionLogFields returns the structured fields shared by every endpoint
// transition log entry. They never include endpoint URLs or credentials.
func transitionLogFields(symID, trigger string, epoch uint64) csmlog.Fields {
	return csmlog.Fields{
		"symID":                     symID,
		"trigger":                   trigger,
		"endpoint_transition_epoch": epoch,
	}
}

func backendPathName(p backendPath) string {
	if p == backendU4P104 {
		return "backendU4P104"
	}
	return "backendLegacy"
}

// handleVersionRefresh is the versionCache refresh hook. It runs after the
// first successful fetch that follows a transition invalidation and reports
// whether the backend path for non-profiled operations changed.
func (s *service) handleVersionRefresh(symID string, t pendingTransition, newDetails *types.VersionDetails) {
	if t.old == nil {
		fields := transitionLogFields(symID, t.trigger, t.epoch)
		fields["new_version"] = newDetails.Version
		csmlog.WithFields(fields).Infof("Version refreshed for array %s; no previous version known, backend path change not evaluated", symID)
		return
	}
	oldVersion := t.old.Version
	oldPath := selectBackendPath(backendSelectionProfile{}, oldVersion)
	newPath := selectBackendPath(backendSelectionProfile{}, newDetails.Version)
	fields := transitionLogFields(symID, t.trigger, t.epoch)
	fields["old_version"] = oldVersion
	fields["new_version"] = newDetails.Version
	fields["backend_path"] = backendPathName(newPath)
	log := csmlog.WithFields(fields)
	if oldPath == newPath {
		log.Infof("Version refreshed for array %s; backend path unchanged (%s)", symID, backendPathName(newPath))
		return
	}
	log.Warnf("Backend path changed for array %s: %s -> %s", symID, backendPathName(oldPath), backendPathName(newPath))
	s.emitEndpointEvent(corev1.EventTypeNormal, endpointEventReason,
		"Array %s endpoint transition detected. Version: %s → %s. Backend path: %s.",
		symID, oldVersion, newDetails.Version, backendPathName(newPath))
}

// initEndpointEventRecorder creates the EndpointBehaviorChanged recorder with
// its own source component, separate from the Metro recorder. No-op when
// already initialised or when running outside a cluster.
func (s *service) initEndpointEventRecorder() {
	s.endpointEventRecorderOnce.Do(func() {
		if s.endpointEventRecorder != nil {
			return
		}
		config, err := rest.InClusterConfig()
		if err != nil {
			csmlog.Warnf("Endpoint event recorder: in-cluster config unavailable (%v) — events will not be posted", err)
			return
		}
		clientset, err := kubernetes.NewForConfig(config)
		if err != nil {
			csmlog.Warnf("Endpoint event recorder: kubernetes client unavailable (%v) — events will not be posted", err)
			return
		}
		scheme := runtime.NewScheme()
		if err := corev1.AddToScheme(scheme); err != nil {
			csmlog.Warnf("Endpoint event recorder: scheme setup failed (%v) — events will not be posted", err)
			return
		}
		bc := record.NewBroadcaster()
		bc.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: clientset.CoreV1().Events("")})
		s.endpointEventRecorder = bc.NewRecorder(scheme, corev1.EventSource{Component: endpointEventSource})
		s.endpointEventBroadcaster = bc
	})
}

// emitEndpointEvent posts an endpoint-transition event on the controller Pod.
func (s *service) emitEndpointEvent(eventType, reason, messageFmt string, args ...interface{}) {
	s.initEndpointEventRecorder()
	if s.endpointEventRecorder == nil {
		return
	}
	s.endpointEventRecorder.Eventf(s.controllerEventObjectRef(), eventType, reason, messageFmt, args...)
}
