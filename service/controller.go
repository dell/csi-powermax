/*
 Copyright © 2021-2026 Dell Inc. or its subsidiaries. All Rights Reserved.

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
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dell/csmlog"

	"github.com/dell/csi-powermax/v2/pkg/file"

	"github.com/dell/csi-powermax/v2/pkg/symmetrix"
	pmax "github.com/dell/gopowermax/v2"

	csiext "github.com/dell/dell-csi-extensions/replication"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// constants
const (
	cylinderSizeInBytes    = 1966080
	MiBSizeInBytes         = 1048576
	DefaultVolumeSizeBytes = 1073741824
	// MinVolumeSizeBytes - This is the minimum volume size in bytes. This is equal to
	// the number of bytes to create a volume which requires 1 cylinder less than
	// the number of bytes required for 50 MB
	MinVolumeSizeBytes = 51118080
	// MaxVolumeSizeBytes - This is the maximum volume size in bytes. This is equal to
	// the minimum number of bytes required to create a 65 TB volume on PowerMax arrays
	MaxVolumeSizeBytes       = 70368745881600
	errUnknownAccessType     = "unknown access type is not Block or Mount"
	errUnknownAccessMode     = "access mode cannot be UNKNOWN"
	errNoMultiNodeWriter     = "multi-node with writer(s) only supported for block access type"
	StoragePoolCacheDuration = 4 * time.Hour
	MaxVolIdentifierLength   = 64
	// MaxPowerMaxObjectNameLength is the maximum length of a host, storage group
	// or masking view name accepted by PowerMax.
	MaxPowerMaxObjectNameLength  = 64
	MaxPortGroupIdentifierLength = 64
	MaxFCPortsInPortGroup        = 32
	MaxStorageGroupNameLength    = 64
	MaxClusterPrefixLength       = 3
	CSIPrefix                    = "csi"
	DeletionPrefix               = "_DEL"
	CsiHostPrefix                = "csi-node-"
	HostMgmtModeCreate           = "create"
	HostMgmtModeAdopt            = "adopt"
	HostMgmtModeDefault          = HostMgmtModeCreate
	// DefaultHostAdoptionMinOverlapRatio is the default minimum fraction of a node's
	// expected WWPNs that must be present on a host for BFS adoption (>50% majority).
	DefaultHostAdoptionMinOverlapRatio = 0.5
	CsiMVPrefix                        = "csi-mv-"
	CsiNoSrpSGPrefix                   = "csi-no-srp-sg-"
	CsiVolumePrefix                    = "csi-"
	CsiRepSGPrefix                     = "csi-rep-sg-"
	PublishContextDeviceWWN            = "DEVICE_WWN"
	RemotePublishContextDeviceWWN      = "REMOTE_DEVICE_WWN"
	PublishContextLUNAddress           = "LUN_ADDRESS"
	RemotePublishContextLUNAddress     = "REMOTE_LUN_ADDRESS"
	PortIdentifiers                    = "PORT_IDENTIFIERS"
	RemotePortIdentifiers              = "REMOTE_PORT_IDENTIFIERS"
	PortIdentifierKeyCount             = "PORT_IDENTIFIER_KEYS"
	RemotePortIdentifierKeyCount       = "REMOTE_PORT_IDENTIFIER_KEYS"
	MaxPortIdentifierLength            = 128
	FCSuffix                           = "-FC"
	NVMETCPSuffix                      = "-NVMETCP"
	PGSuffix                           = "PG"
	notFound                           = "not found"      // error message from s.GetVolumeByID when volume not found
	cannotBeFound                      = "Could not find" // error message from pmax when volume not found
	fileSystemUnsupported              = "File operations supported only on EEM"
	errorNotFound                      = "cannot be found"
	failedToValidateVolumeNameAndID    = "Failed to validate combination of Volume Name and Volume ID"
	IscsiTransportProtocol             = "ISCSI"
	FcTransportProtocol                = "FC"
	NvmeTCPTransportProtocol           = "NVMETCP"
	MaxSnapIdentifierLength            = 32
	SnapDelPrefix                      = "DEL"
	delSrcTag                          = "DS"
	StorageGroup                       = "StorageGroup"
	Async                              = "ASYNC"
	Sync                               = "SYNC"
	Metro                              = "METRO"
	ActiveActive                       = "ActiveActive"
	ActiveBias                         = "ActiveBias"
	Consistent                         = "Consistent"
	Synchronized                       = "Synchronized"
	FailedOver                         = "Failed Over"
	Suspended                          = "Suspended"
	Invalid                            = "Invalid"
	Split                              = "Split"
	Partitioned                        = "Partitioned"
	SyncInProgress                     = "SyncInProg"
	Vsphere                            = "VSPHERE"
	MigrationActionCommit              = "Commit"
	HostLimitName                      = "HostLimitName"
	HostLimits                         = "hostLimits"
	HostIOLimitMBSec                   = "HostIOLimitMBSec"
	HostIOLimitIOSec                   = "HostIOLimitIOSec"
	DynamicDistribution                = "DynamicDistribution"
	NFS                                = "nfs"
	NASServerName                      = "nasServer"
	fileSystemID                       = "file_system_id"
	FcIscsiID                          = "SCSI_FC"
	v4ModelThreshold                   = 59
)

// Keys for parameters to CreateVolume
const (
	SymmetrixIDParam  = "SYMID"
	ServiceLevelParam = "ServiceLevel"
	ContentSource     = "VolumeContentSource"
	StoragePoolParam  = "SRP"
	// If storage_group is set, this over-rides the generation of the Storage Group from SLO/SRP
	StorageGroupParam        = "StorageGroup"
	ThickVolumesParam        = "ThickVolumes" // "true" or "false" or "" (defaults thin)
	ApplicationPrefixParam   = "ApplicationPrefix"
	HostLimitNameParam       = "HostLimitName"
	HostIOLimitMBSecParam    = "HostIOLimitMBSec"
	HostIOLimitIOSecParam    = "HostIOLimitIOSec"
	DynamicDistributionParam = "DynamicDistribution"

	CapacityGB = "CapacityGB"
	// ArrayIDVolumeAttribute exposes the serial number of the PowerMax array
	// a volume was provisioned on in the CreateVolume VolumeContext.
	// The value always equals the array serial embedded in the volume handle
	// and is stable across the volume's life.
	ArrayIDVolumeAttribute = "ArrayID"
	uCode5978              = 5978
	uCodeELMSR             = 221
	// These params will be in replication enabled storage class
	RepEnabledParam              = "isReplicationEnabled"
	LocalRDFGroupParam           = "RdfGroup"
	RemoteRDFGroupParam          = "RemoteRDFGroup"
	RemoteSymIDParam             = "RemoteSYMID"
	RemoteVolumeIDParam          = "RemoteVolumeID"
	ReplicationModeParam         = "RdfMode"
	CSIPVCNamespace              = "csi.storage.k8s.io/pvc/namespace"
	CSIPersistentVolumeName      = "csi.storage.k8s.io/pv/name"
	CSIPersistentVolumeClaimName = "csi.storage.k8s.io/pvc/name"
	// These map to the above fields in the form of HTTP header names.
	HeaderPersistentVolumeName           = "x-csi-pv-name"
	HeaderPersistentVolumeClaimName      = "x-csi-pv-claimname"
	HeaderPersistentVolumeClaimNamespace = "x-csi-pv-namespace"
	RemoteServiceLevelParam              = "RemoteServiceLevel"
	RemoteSRPParam                       = "RemoteSRP"
	BiasParam                            = "Bias"
	FsTypeParam                          = "csi.storage.k8s.io/fstype"
	AllowRootParam                       = "allowRoot"
	NVMETCPHostType                      = "NVMe/TCP"
)

// Pair - structure which holds a pair
type Pair struct {
	first, second interface{}
}

var nodeCache sync.Map

// Information cached about a pmax
type pmaxCachedInformation struct {
	// Existence of a StoragePool discovered at indicated time
	knownStoragePools map[string]time.Time
	// Pair of a map containing dirPortKey to portIdentifier mapping
	// and a timestamp indicating when this map was created
	portIdentifiers *Pair
}

// Initializes a pmaxCachedInformation type
func (p *pmaxCachedInformation) initialize() {
	p.knownStoragePools = make(map[string]time.Time)
	p.portIdentifiers = nil
}

func getPmaxCache(symID string) *pmaxCachedInformation {
	if pmaxCache == nil {
		pmaxCache = make(map[string]*pmaxCachedInformation)
	}
	if pmaxCache[symID] != nil {
		return pmaxCache[symID]
	}
	info := &pmaxCachedInformation{}
	info.initialize()
	pmaxCache[symID] = info
	return info
}

var (
	validSLO = [...]string{"Diamond", "Platinum", "Gold", "Silver", "Bronze", "Optimized", "None"}

	// A map of the symmetrixID to the pmaxCachedInformation structure for that pmax
	pmaxCache map[string]*pmaxCachedInformation

	// Quickly fail if there is too much load
	controllerPendingState = pendingState{
		pendingMutex: &sync.Mutex{},
	}
	snapshotPendingState = pendingState{
		pendingMutex: &sync.Mutex{},
	}

	// Retry delay for retrying GetMaskingViewConnections
	getMVConnectionsDelay = 30 * time.Second
)

// isValidSLO checks whether the given service level is one of the known-valid values.
func isValidSLO(slo string) bool {
	for _, val := range validSLO {
		if slo == val {
			return true
		}
	}
	return false
}

func (s *service) GetPortIdentifier(ctx context.Context, symID string, dirPortKey string, pmaxClient pmax.Pmax) (string, error) {
	s.cacheMutex.Lock()
	defer s.cacheMutex.Unlock()
	portIdentifier := ""
	cache := getPmaxCache(symID)
	cacheExpired := false
	if cache == nil {
		return "", fmt.Errorf("Internal error - cache pointer is empty")
	}
	if cache.portIdentifiers != nil {
		portTimeStamp := cache.portIdentifiers.second.(time.Time)
		if time.Now().Sub(portTimeStamp) < s.storagePoolCacheDuration {
			// We have a valid cache entry
			dirPortKeys := cache.portIdentifiers.first.(map[string]string)
			portIdentifier, ok := dirPortKeys[dirPortKey]
			if ok {
				csmlog.WithContext(ctx).Debug("Cache hit for :" + dirPortKey)
				return portIdentifier, nil
			}
		} else {
			cacheExpired = true
		}
	}
	// Example dirPortKeys: FA-1D:4 (FC), SE-1E:24 (ISCSI)
	dirPortDetails := strings.Split(dirPortKey, ":")
	dirID := dirPortDetails[0]
	portNumber := dirPortDetails[1]
	// Fetch the port details
	port, err := pmaxClient.GetPort(ctx, symID, dirID, portNumber)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("Couldn't get port details for %s. Error: %s", dirPortKey, err.Error())
		return "", err
	}
	csmlog.WithContext(ctx).Debugf("Symmetrix ID: %s, DirPortKey: %s, Port type: %s",
		symID, dirPortKey, port.SymmetrixPort.Type)
	if !strings.Contains(port.SymmetrixPort.Identifier, "iqn") && !strings.Contains(port.SymmetrixPort.Identifier, "nqn") {
		// Add "0x" to the FC Port WWN as that is used by gofsutils to differentiate between FC and ISCSI
		portIdentifier = "0x"
	}
	portIdentifier += port.SymmetrixPort.Identifier
	if cache.portIdentifiers != nil {
		if cacheExpired {
			// Invalidate all the values in cache for this symmetrix
			csmlog.WithContext(ctx).Debug("Cache expired. Rebuilding port identifier cache with entry for : " + dirPortKey)
			dirPortKeys := make(map[string]string)
			dirPortKeys[dirPortKey] = portIdentifier
			cache.portIdentifiers = &Pair{
				first:  dirPortKeys,
				second: time.Now(),
			}
		} else {
			// We are adding a new port identifier to the cache
			csmlog.WithContext(ctx).Debug("Adding value to port identifier cache for :" + dirPortKey)
			dirPortKeys := cache.portIdentifiers.first.(map[string]string)
			dirPortKeys[dirPortKey] = portIdentifier
		}
	} else {
		// Build the cache
		dirPortKeys := make(map[string]string)
		dirPortKeys[dirPortKey] = portIdentifier
		cache.portIdentifiers = &Pair{
			first:  dirPortKeys,
			second: time.Now(),
		}
		csmlog.WithContext(ctx).Debug("Port identifier cache created with entry for :" + dirPortKey)
	}
	return portIdentifier, nil
}

// GetPowerMaxClient returns a valid client based on arrays
func (s *service) GetPowerMaxClient(primarySymID string, arrayIDs ...string) (pmax.Pmax, error) {
	if len(arrayIDs) > 0 && arrayIDs[0] != "" {
		return symmetrix.GetPowerMaxClient(primarySymID, arrayIDs...)
	}
	return symmetrix.GetPowerMaxClient(primarySymID)
}

// getDynamicSG identifies the most suitable Storage Group (SG) for volume placement on a given PowerMax array.
// It retrieves real-time volume counts from the array and selects the SG matching the base name or
// its suffixed versions (e.g., base--1) that has the lowest volume count under the allowed limit.
//
// Parameters:
//   - ctx: Context for tracing and cancellation.
//   - arrayID: The unique identifier of the target PowerMax array.
//   - baseSGName: The primary name/prefix used to identify compatible storage groups.
//   - s: The service instance providing the PowerMax client.
//
// Returns:
//   - sgName: The name of the best existing SG or a proposed new SG name.
//   - needsCreation: A boolean indicating if the proposed sgName must be created on the array.
//   - err: Error if the array client cannot be reached or array limits are exceeded.
func getDynamicSG(ctx context.Context, arrayID, baseSGName string, s *service) (string, bool, error) {
	pmaxClient, err := s.GetPowerMaxClient(arrayID)
	if err != nil {
		return "", false, fmt.Errorf("failed to get PowerMax client for array %s: %w", arrayID, err)
	}

	// Get storage group volume counts from the array
	sgVolumeCounts, err := pmaxClient.GetStorageGroupVolumeCounts(ctx, arrayID, baseSGName)
	if err != nil {
		return "", false, fmt.Errorf("failed to get storage group volume counts for array %s: %w", arrayID, err)
	}

	var validID *regexp.Regexp
	if baseSGName != "" {
		// Pattern matches baseName--[digits] exactly
		pattern := "^" + regexp.QuoteMeta(baseSGName) + "--\\d+$"
		validID, _ = regexp.Compile(pattern)
	}

	csmlog.WithContext(ctx).Infof("getDynamicSG called for array: %s, base name: %s", arrayID, baseSGName)

	var bestSG string
	minCount := sgVolumeLimit
	sgCounts := make(map[string]int)

	for _, sg := range sgVolumeCounts.StorageGroups {
		isMatch := sg.ID == baseSGName
		if !isMatch && validID != nil && validID.MatchString(sg.ID) {
			isMatch = true
		}

		if isMatch {
			sgCounts[sg.ID] = sg.VolumeCount
			// Track the SG with the absolute lowest volume count
			if sg.VolumeCount < minCount {
				minCount = sg.VolumeCount
				bestSG = sg.ID
			}
		}
	}

	// If no storage groups found at all, start with the base name
	if len(sgCounts) == 0 {
		csmlog.WithContext(ctx).Infof("No storage groups found matching prefix: %s. Proposing base name.", baseSGName)
		return baseSGName, true, nil
	}

	csmlog.WithContext(ctx).Debug(printSGCounts(sgCounts, arrayID))

	// If we found an existing SG that hasn't hit the limit, return the one with the least volumes
	if bestSG != "" {
		csmlog.WithContext(ctx).Infof("Selected best existing SG: %s with %d volumes", bestSG, minCount)
		return bestSG, false, nil
	}

	// All existing matching SGs are full (>= sgVolumeLimit).
	// Propose a new name using an incrementing suffix.
	suffixIndex := 0
	for {
		var proposedName string
		if suffixIndex == 0 {
			proposedName = baseSGName
		} else {
			proposedName = fmt.Sprintf("%s--%d", baseSGName, suffixIndex)
		}

		// Check if the proposed name is available (not in the list we got from the array)
		if _, exists := sgCounts[proposedName]; !exists {
			csmlog.WithContext(ctx).Infof("All existing SGs full. Proposing new SG: %s", proposedName)
			return proposedName, true, nil
		}

		suffixIndex++
	}
}

func printSGCounts(sgCounts map[string]int, arrayID string) string {
	var sb strings.Builder
	sb.WriteString("\n")
	sb.WriteString("#### Storage Group Volume Counts for array: " + arrayID + ":\n")
	for id, count := range sgCounts {
		sb.WriteString(fmt.Sprintf("  SG ID: %s, Volume Count: %d\n", id, count))
	}
	sb.WriteString("\n")
	return sb.String()
}

func (s *service) CreateVolume(
	ctx context.Context,
	req *csi.CreateVolumeRequest) (
	*csi.CreateVolumeResponse, error,
) {
	start := time.Now()
	defer func() {
		csmlog.WithContext(ctx).WithFields(csmlog.Fields{
			csmlog.FieldOperation: "CreateVolume",
			csmlog.FieldProtocol:  s.opts.TransportProtocol,
		}).TrackDuration(start).Infof("CreateVolume completed")
	}()
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "CreateVolume",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("CreateVolume called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}

	accessibility := req.GetAccessibilityRequirements()

	var symmIDFoundInAZ bool
	params := req.GetParameters()
	params = mergeStringMaps(params, req.GetSecrets())
	if err := validatePowerMaxXFSFormatVersion(params[KeyXFSFormatVersion]); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	symmetrixID := params[SymmetrixIDParam]
	if symmetrixID == "" {
		csmlog.WithContext(ctx).Debug("SYMID not provided in parameters, will check accessibility requirements")

		var err error
		symmetrixID, err = s.selectArrayFromTopologyRequirement(accessibility)
		if err != nil {
			csmlog.WithContext(ctx).Error(err.Error())
			return nil, err
		}

		symmIDFoundInAZ = true
	} else if unavailable, reason := s.isArrayUnavailable(symmetrixID); unavailable {
		// StorageClass-targeted (SYMID) selection must fail clearly
		// when the targeted array is unavailable - no silent fallback to
		// pool-based selection.
		csmlog.WithContext(ctx).Errorf("targeted array %s is unavailable: %s", symmetrixID, reason)
		return nil, status.Errorf(codes.FailedPrecondition, "targeted array %s is unavailable: %s", symmetrixID, reason)
	}

	imp, err := importRequestFor(ctx, s.kubeClient(), params)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		eventType, reason := importEventFor(err)
		s.emitImportEvent(params[CSIPersistentVolumeClaimName], params[CSIPVCNamespace], eventType, reason, status.Convert(err).Message())
		return nil, err
	}
	// Gather the candidate arrays for potential failover (only used when
	// symmIDFoundInAZ is true, i.e., topology-based selection). For
	// SYMID-targeted selection, candidates remains nil and no failover
	// is attempted (AC-007).
	var candidates []string
	var zone string
	if symmIDFoundInAZ {
		candidates = s.checkTopologyRequirements(accessibility.GetPreferred())
		if len(candidates) == 0 {
			candidates = s.checkTopologyRequirements(accessibility.GetRequisite())
		}
		zone = zoneFromTopologyRequirement(accessibility)
	}

	// Attempt provisioning with failover on connectivity errors (FR-2).
	// For topology-based selection, retry with the next available array
	// up to MaxFailoverRetries times. For SYMID-targeted selection, no
	// failover is attempted.
	attemptCount := 0
	for {
		attemptCount++

		// Increment in-flight counter for this array (FR-2 concurrent request distribution)
		if s.capCache != nil {
			s.capCache.incInFlight(symmetrixID)
		}

		resp, err := s.doCreateVolume(ctx, req, symmetrixID, reqID, params, symmIDFoundInAZ, imp)
		s.emitImportResult(imp, params, symmetrixID, err)

		// Decrement in-flight counter after provisioning attempt
		if s.capCache != nil {
			s.capCache.decInFlight(symmetrixID)
		}

		if err == nil {
			// FR-3: record the provisioning operation against the array that
			// actually succeeded (do not count failed failover attempts).
			s.multiArrayMetrics.incProvisioning(s.zoneForArray(symmetrixID), symmetrixID)
			return resp, nil
		}

		// Check if this is a connectivity error eligible for failover
		if !symmIDFoundInAZ || !isConnectivityError(err) {
			// SYMID-targeted selection or non-connectivity error: no failover
			csmlog.WithContext(ctx).Errorf("CreateVolume failed for array %s: %v", symmetrixID, err)
			return nil, err
		}

		// Connectivity error with topology-based selection: attempt failover
		csmlog.WithContext(ctx).Warnf("connectivity error during CreateVolume on array %s: %v; attempting failover", symmetrixID, err)

		nextArrayID, failoverErr := s.handleConnectivityFailover(zone, symmetrixID, candidates, attemptCount)
		if failoverErr != nil {
			// No more arrays available or retry limit reached
			return nil, failoverErr
		}

		symmetrixID = nextArrayID
	}
}

// doCreateVolume performs the actual volume creation on a specific array.
// This is extracted from CreateVolume to support the failover retry loop.
func (s *service) doCreateVolume(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
	symmetrixID, reqID string,
	params map[string]string,
	symmIDFoundInAZ bool,
	imp *importRequest,
) (*csi.CreateVolumeResponse, error) {
	pmaxClient, err := s.GetPowerMaxClient(symmetrixID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}
	// Get the parameters
	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		return nil, err
	}

	versionDetails, err := s.getVersionCache().getOrFetchVersionDetails(ctx, symmetrixID, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Error("Error in getversion API " + err.Error())
		return nil, status.Errorf(codes.Internal, "Error in getVersion API: %s", err.Error())
	}
	version := versionDetails.Version
	var apiVersion int
	if versionDetails.APIVersion != "" {
		apiVersion, err = strconv.Atoi(versionDetails.APIVersion)
		if err != nil {
			csmlog.WithContext(ctx).Error("Error parsing getVersion" + err.Error())
			return nil, status.Errorf(codes.Internal, "Error in parsing getVersion: %s", err.Error())
		}
	}

	if imp != nil {
		if req, err = s.importAsClone(ctx, req, *imp, params, pmaxClient); err != nil {
			return nil, err
		}
	}

	resp, err := s.createVolumeOnSelectedPath(ctx, req, pmaxClient, symmetrixID, reqID, params, symmIDFoundInAZ, version, apiVersion)
	if err != nil {
		if imp != nil {
			return nil, importCloneError{err}
		}
		return nil, err
	}
	if resp != nil && resp.GetVolume() != nil {
		volume := resp.GetVolume()
		if params[KeyXFSFormatVersion] != "" && volume.VolumeContext == nil {
			volume.VolumeContext = make(map[string]string)
		}
		addPowerMaxXFSVersionToContext(volume.GetVolumeContext(), params)
	}
	return resp, nil
}

func (s *service) createMetroVolume(ctx context.Context, req *csi.CreateVolumeRequest, reqID, storagePoolID, symID, storageGroupName, serviceLevel, thick, remoteSymID, localRDFGrpNo, remoteRDFGrpNo, remoteServiceLevel, remoteSRPID, namespace, applicationPrefix, bias, hostLimitName, hostMBsec, hostIOsec, hostDynDist string) (*csi.CreateVolumeResponse, error) {
	repMode := Metro
	accessibility := req.GetAccessibilityRequirements()
	pmaxClient, err := s.GetPowerMaxClient(symID, remoteSymID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}

	// Get the required capacity
	cr := req.GetCapacityRange()

	// validate size on R1
	requiredCylinders, err := s.validateVolSize(ctx, cr, symID, storagePoolID, pmaxClient)
	if err != nil {
		return nil, err
	}

	// validate size on R2
	_, err = s.validateVolSize(ctx, cr, remoteSymID, remoteSRPID, pmaxClient)
	if err != nil {
		return nil, err
	}

	// params from snapshot request
	var srcVolID, srcSnapID string
	var symmID, SrcDevID, snapID string
	var srcVol *types.Volume
	var volContent string
	// When content source is specified, the size of the new volume
	// is determined based on the size of the source volume in the
	// snapshot. The size of the new volume to be created should be
	// greater than or equal to the size of snapshot source
	contentSource := req.GetVolumeContentSource()
	if contentSource != nil {
		switch req.GetVolumeContentSource().GetType().(type) {
		case *csi.VolumeContentSource_Volume:
			srcVolID = req.GetVolumeContentSource().GetVolume().GetVolumeId()
			if srcVolID != "" {
				_, symmID, SrcDevID, _, _, err = s.parseCsiID(srcVolID)
				if err != nil {
					// We couldn't comprehend the identifier.
					csmlog.WithContext(ctx).Error("Could not parse CSI VolumeId: " + srcVolID)
					return nil, status.Error(codes.InvalidArgument, "Source volume identifier not in supported format")
				}
				volContent = srcVolID
			}
			break
		case *csi.VolumeContentSource_Snapshot:
			srcSnapID = req.GetVolumeContentSource().GetSnapshot().GetSnapshotId()
			if srcSnapID != "" {
				snapID, symmID, SrcDevID, _, _, err = s.parseCsiID(srcSnapID)
				if err != nil {
					// We couldn't comprehend the identifier.
					csmlog.WithContext(ctx).Error("Snapshot identifier not in supported format: " + srcSnapID)
					return nil, status.Error(codes.InvalidArgument, "Snapshot identifier not in supported format")
				}
				volContent = snapID
			}
			break
		default:
			return nil, status.Error(codes.InvalidArgument, "VolumeContentSource is missing volume and snapshot source")
		}
		// check snapshot is licensed
		if err := s.IsSnapshotLicensed(ctx, symmID, pmaxClient); err != nil {
			csmlog.WithContext(ctx).Error("Error - " + err.Error())
			// Return NotFound if the array is not being managed
			if errors.Is(err, ErrArrayNotManaged) {
				return nil, status.Error(codes.NotFound, err.Error())
			}
			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	if SrcDevID != "" && symmID != "" {
		if symmID != symID {
			csmlog.WithContext(ctx).Error("The volume content source is in different PowerMax array")
			return nil, status.Errorf(codes.InvalidArgument, "The volume content source is in different PowerMax array")
		}
		srcVol, err = pmaxClient.GetVolumeByID(ctx, symID, SrcDevID)
		if err != nil {
			csmlog.WithContext(ctx).Error("Volume content source volume couldn't be found in the array: " + err.Error())
			return nil, status.Errorf(codes.InvalidArgument, "Volume content source volume couldn't be found in the array: %s", err.Error())
		}
		// reset the volume size to match with source
		if requiredCylinders < srcVol.CapacityCYL {
			csmlog.WithContext(ctx).Error("Capacity specified is smaller than the source")
			return nil, status.Error(codes.InvalidArgument, "Requested capacity is smaller than the source")
		}
	}

	// Validate volume capabilities
	vcs := req.GetVolumeCapabilities()
	if vcs != nil {
		isBlock := accTypeIsBlock(vcs)
		if isBlock && !s.opts.EnableBlock {
			return nil, status.Error(codes.InvalidArgument, "Block Volume Capability is not supported")
		}
	}

	// Get the volume name
	volumeName := req.GetName()
	if volumeName == "" {
		csmlog.WithContext(ctx).Error("Name cannot be empty")
		return nil, status.Error(codes.InvalidArgument,
			"Name cannot be empty")
	}

	// Get the Volume prefix from environment
	volumePrefix := s.getClusterPrefix()
	maxLength := MaxVolIdentifierLength - len(volumePrefix) - len(s.getClusterPrefix()) - len(CsiVolumePrefix) - 1
	// First get the short volume name
	shortVolumeName := truncateString(volumeName, maxLength)
	// Form the volume identifier using short volume name and namespace
	var namespaceSuffix string
	if namespace != "" {
		namespaceSuffix = "-" + namespace
	}
	volumeIdentifier := fmt.Sprintf("%s%s-%s%s", CsiVolumePrefix, s.getClusterPrefix(), shortVolumeName, namespaceSuffix)
	// Storage Group is required to be derived from the parameters (such as service level and storage resource pool which are supplied in parameters)
	// Storage Group Name can optionally be supplied in the parameters (for testing) to over-ride the default.
	var remoteStorageGroupName string
	if storageGroupName == "" {
		if applicationPrefix == "" {
			storageGroupName = fmt.Sprintf("%s-%s-%s-%s-SG", CSIPrefix, s.getClusterPrefix(),
				serviceLevel, storagePoolID)
			remoteStorageGroupName = fmt.Sprintf("%s-%s-%s-%s-SG", CSIPrefix, s.getClusterPrefix(),
				remoteServiceLevel, remoteSRPID)
		} else {
			storageGroupName = fmt.Sprintf("%s-%s-%s-%s-%s-SG", CSIPrefix, s.getClusterPrefix(),
				applicationPrefix, serviceLevel, storagePoolID)
			remoteStorageGroupName = fmt.Sprintf("%s-%s-%s-%s-%s-SG", CSIPrefix, s.getClusterPrefix(),
				applicationPrefix, remoteServiceLevel, remoteSRPID)
		}
		if hostLimitName != "" {
			storageGroupName = fmt.Sprintf("%s-%s", storageGroupName, hostLimitName)
			remoteStorageGroupName = fmt.Sprintf("%s-%s", remoteStorageGroupName, hostLimitName)

		}
	}
	// localProtectionGroupID refers to name of Storage Group which has protected local volumes
	// remoteProtectionGroupID refers to name of Storage Group which has protected remote volumes
	localProtectionGroupID := buildProtectionGroupID(namespace, localRDFGrpNo, repMode)
	remoteProtectionGroupID := buildProtectionGroupID(namespace, remoteRDFGrpNo, repMode)

	// log all parameters used in CreateVolume call
	fields := map[string]interface{}{
		"SymmetrixID":                        symID,
		"SRP":                                storagePoolID,
		"Accessibility":                      accessibility,
		"ApplicationPrefix":                  applicationPrefix,
		"volumeIdentifier":                   volumeIdentifier,
		"requiredCylinders":                  requiredCylinders,
		"storageGroupName":                   storageGroupName,
		"CSIRequestID":                       reqID,
		"SourceSnapshot":                     srcSnapID,
		"ReplicationEnabled":                 "true",
		"RemoteSymmID":                       remoteSymID,
		"LocalRDFGroup":                      localRDFGrpNo,
		"RemoteRDFGroup":                     remoteRDFGrpNo,
		"SRDFMode":                           repMode,
		"LocalProtectionGroupID":             localProtectionGroupID,
		"RemoteProtectionGroupID":            remoteProtectionGroupID,
		HeaderPersistentVolumeClaimNamespace: namespace,
	}
	csmlog.WithFields(fields).Info("Executing CreateVolume with following fields")

	// isSGUnprotected is set to true only if SG has a replica, eg if the SG is new
	isSGUnprotected := false
	psg, err := s.getOrCreateProtectedStorageGroup(ctx, symID, localProtectionGroupID, namespace, localRDFGrpNo, repMode, reqID, pmaxClient)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Error in getOrCreateProtectedStorageGroup: (%s)", err.Error())
	}
	if psg != nil && psg.Rdf == true {
		// Check the direction of SG
		// Creation of replicated volume is allowed in an SG of type R1
		err := s.VerifyProtectedGroupDirection(ctx, symID, localProtectionGroupID, localRDFGrpNo, pmaxClient)
		if err != nil {
			return nil, err
		}
	} else {
		isSGUnprotected = true
	}

	// Check existence of the Storage Group and create if necessary on R1.
	sgOnR1, err := pmaxClient.GetStorageGroup(ctx, symID, storageGroupName)
	if err != nil || sgOnR1 == nil {
		csmlog.WithContext(ctx).Debug(fmt.Sprintf("Unable to find storage group: %s", storageGroupName))
		hostLimitsParam := &types.SetHostIOLimitsParam{
			HostIOLimitMBSec:    hostMBsec,
			HostIOLimitIOSec:    hostIOsec,
			DynamicDistribution: hostDynDist,
		}
		optionalPayload := make(map[string]interface{})
		optionalPayload[HostLimits] = hostLimitsParam
		if *hostLimitsParam == (types.SetHostIOLimitsParam{}) {
			optionalPayload = nil
		}
		_, err := pmaxClient.CreateStorageGroup(ctx, symID, storageGroupName, storagePoolID,
			serviceLevel, thick == "true", optionalPayload)
		if err != nil {
			csmlog.WithContext(ctx).Error("Error creating storage group on R1: " + err.Error())
			return nil, status.Errorf(codes.Internal, "Error creating storage group: %s", err.Error())
		}
	}
	// Check existence of Storage Group and create if necessary on R2.
	sgOnR2, err := pmaxClient.GetStorageGroup(ctx, remoteSymID, remoteStorageGroupName)
	if err != nil || sgOnR2 == nil {
		csmlog.WithContext(ctx).Debug(fmt.Sprintf("Unable to find storage group: %s", remoteStorageGroupName))
		hostLimitsParam := &types.SetHostIOLimitsParam{
			HostIOLimitMBSec:    hostMBsec,
			HostIOLimitIOSec:    hostIOsec,
			DynamicDistribution: hostDynDist,
		}
		optionalPayload := make(map[string]interface{})
		optionalPayload[HostLimits] = hostLimitsParam
		if *hostLimitsParam == (types.SetHostIOLimitsParam{}) {
			optionalPayload = nil
		}
		_, err := pmaxClient.CreateStorageGroup(ctx, remoteSymID, remoteStorageGroupName, remoteSRPID,
			remoteServiceLevel, thick == "true", optionalPayload)
		if err != nil {
			csmlog.WithContext(ctx).Error("Error creating storage group on R2: " + err.Error())
			return nil, status.Errorf(codes.Internal, "Error creating storage group: %s", err.Error())
		}
	}

	var vol *types.Volume
	// Idempotency test. We will read the volume and check for:
	// 1. Existence of a volume with matching volume name
	// 2. Matching cylinderSize
	// 3. Is a member of the storage group
	// 4. Is a snapshot/volume target
	csmlog.WithContext(ctx).Debug("Calling GetVolumeIDList for idempotency test")
	// For now an exact match
	volumeIDList, err := pmaxClient.GetVolumeIDList(ctx, symID, volumeIdentifier, false)
	if err != nil {
		csmlog.WithContext(ctx).Error("Error looking up volume for idempotence check: " + err.Error())
		return nil, status.Errorf(codes.Internal, "Error looking up volume for idempotence check: %s", err.Error())
	}
	alreadyExists := false
	// isLocalVolumePresent restrict CreateVolumeInProtectedSG call if the volume is present in local SG but not in remote SG
	isLocalVolumePresent := false
	// Look up the volume(s), if any, returned for the idempotency check to see if there are any matches
	// We ignore any volume not in the desired storage group (even though they have the same name).
	for _, volumeID := range volumeIDList {
		// Fetch the volume
		csmlog.WithFields(fields).Info("Calling GetVolumeByID for idempotence check")
		vol, err = pmaxClient.GetVolumeByID(ctx, symID, volumeID)
		if err != nil {
			csmlog.WithContext(ctx).Error("Error fetching volume for idempotence check: " + err.Error())
			return nil, status.Errorf(codes.Internal, "Error fetching volume for idempotence check: %s", err.Error())
		}
		if len(vol.StorageGroupIDList) < 1 {
			csmlog.WithContext(ctx).Error("Idempotence check: StorageGroupIDList is empty for (%s): " + volumeID)
			return nil, status.Errorf(codes.Internal, "Idempotence check: StorageGroupIDList is empty for (%s)", volumeID)
		}
		matchesStorageGroup := false
		for _, sgid := range vol.StorageGroupIDList {
			if strings.Contains(sgid, storageGroupName) {
				matchesStorageGroup = true
				storageGroupName = sgid
			}
		}
		if matchesStorageGroup && volumeIdentifiersMatch(volumeIdentifier, vol.VolumeIdentifier) {
			if vol.CapacityCYL != requiredCylinders {
				csmlog.WithContext(ctx).Error("A volume with the same name exists but has a different size than required.")
				alreadyExists = true
				continue
			}
			var remoteVolumeID string
			remoteVolumeID, _, err = s.GetRemoteVolumeID(ctx, symID, localRDFGrpNo, vol.VolumeID, pmaxClient)
			if err != nil && !strings.Contains(err.Error(), "The device must be an RDF device") {
				return nil, status.Errorf(codes.Internal, "Failed to fetch rdf pair information for (%s) - Error (%s)", vol.VolumeID, err.Error())
			}
			if remoteVolumeID == "" {
				// Missing corresponding Remote Volume Name for existing local volume
				// The SG is unprotected as Local volume and Local SG exists but missing corresponding SRDF info
				// If the SG was protected, there must exist a corresponding remote replica volume
				csmlog.WithContext(ctx).Debugf("Local Volume already exist, skipping creation (%s)", vol.VolumeID)
				isLocalVolumePresent = true
				continue
			}
			// Check if remote volume is present in default SG on R2
			remoteVol, err := pmaxClient.GetVolumeByID(ctx, remoteSymID, remoteVolumeID)
			if err != nil {
				csmlog.WithContext(ctx).Error("Error fetching remote volume for idempotence check: " + err.Error())
				return nil, status.Errorf(codes.Internal, "Error fetching remote volume for idempotence check: %s", err.Error())
			}
			if err := s.syncRemoteVolumeIdentifierWithRetryFromVolume(
				ctx, remoteSymID, remoteVolumeID, vol.VolumeIdentifier, remoteVol, pmaxClient,
			); err != nil {
				csmlog.WithContext(ctx).Errorf("Failed to synchronize remote volume identifier during idempotent CreateVolume: %s", err.Error())
				return nil, err
			}
			if len(remoteVol.StorageGroupIDList) < 2 {
				// remote volume is not added to default storage group on R2 and local volume is present
				isLocalVolumePresent = true
				continue
			}

			// Check for snapshot target
			if volContent != "" {
				if srcSnapID != "" {
					err = s.LinkSRDFVolToSnapshot(ctx, reqID, symID, srcVol.VolumeID, snapID, localProtectionGroupID, localRDFGrpNo, vol, bias, true, pmaxClient)
					if err != nil {
						return nil, err
					}
				} else if srcVolID != "" {
					// Check if the array is V4 or above
					isV4 := s.isV4OrAbove(ctx, symID, pmaxClient)
					if isV4 {
						// V4 and above, use clone with "establish_terminate" option
						err = s.LinkSRDFCloneVolume(ctx, reqID, symID, srcVol, vol, localProtectionGroupID, localRDFGrpNo, "false", pmaxClient)
						if err != nil {
							return nil, status.Errorf(codes.Internal, "Failed to create SRDF volume from volume (%s)", err.Error())
						}
					} else {
						// V3 or below, use legacy SnapVx clone
						tmpSnapID := fmt.Sprintf("%s%s-%d", TempSnap, s.getClusterPrefix(), time.Now().Nanosecond())
						err = s.LinkSRDFVolToVolume(ctx, reqID, symID, srcVol, vol, tmpSnapID, localProtectionGroupID, localRDFGrpNo, "false", false, pmaxClient)
						if err != nil {
							return nil, status.Errorf(codes.Internal, "Failed to create SRDF volume from volume (%s)", err.Error())
						}
					}
				}
			}

			csmlog.WithFields(fields).Info("Idempotent volume detected, returning success")
			vol.VolumeID = fmt.Sprintf("%s-%s:%s-%s:%s", volumeIdentifier, symID, remoteSymID, vol.VolumeID, remoteVolumeID)
			volResp := s.getCSIVolume(vol)
			volResp.ContentSource = contentSource
			// Set the volume context
			attributes := map[string]string{
				ServiceLevelParam: serviceLevel,
				StoragePoolParam:  storagePoolID,
				path.Join(s.opts.ReplicationContextPrefix, SymmetrixIDParam): symID,
				ArrayIDVolumeAttribute: symID,
				CapacityGB:             fmt.Sprintf("%.2f", vol.CapacityGB),
				ContentSource:          volContent,
				StorageGroup:           storageGroupName,
				// Format the time output
				"CreationTime": time.Now().Format("20060102150405"),
			}
			addReplicationParamsToVolumeAttributes(attributes, s.opts.ReplicationContextPrefix, remoteSymID, repMode, remoteVolumeID, localRDFGrpNo, remoteRDFGrpNo)
			volResp.VolumeContext = attributes
			csiResp := &csi.CreateVolumeResponse{
				Volume: volResp,
			}

			// For Metro volumes, build topology that includes both local and remote arrays
			// so the PV's node affinity allows scheduling on nodes at either site
			volResp.AccessibleTopology = s.buildMetroAccessibleTopology(accessibility, symID, remoteSymID)
			return csiResp, nil
		}
	}
	if alreadyExists {
		csmlog.WithContext(ctx).Error("A volume with the same name " + volumeName + "exists but has a different size than requested. Use a different name.")
		return nil, status.Errorf(codes.AlreadyExists, "A volume with the same name %s exists but has a different size than requested. Use a different name.", volumeName)
	}

	// CSI specific metadata for authorization
	headerMetadata := addMetaData(req.GetParameters())

	// Let's create the volume
	if !isLocalVolumePresent {
		vol, err = pmaxClient.CreateVolumeInStorageGroupS(ctx, symID, storageGroupName, volumeIdentifier, requiredCylinders, nil, headerMetadata)
		if err != nil {
			csmlog.WithContext(ctx).Error(fmt.Sprintf("Could not create volume: %s: %s", volumeName, err.Error()))
			return nil, status.Errorf(codes.Internal, "Could not create volume: %s: %s", volumeName, err.Error())
		}
	}

	csmlog.WithContext(ctx).Debugf("RDF: Found Rdf enabled")
	// remote storage group name is kept same as local storage group name
	// Check if volume is already added in SG, else add it
	protectedSGID := s.GetProtectedStorageGroupID(vol.StorageGroupIDList, localRDFGrpNo+"-"+repMode)
	if protectedSGID == "" {
		// Volume is not present in Protected Storage Group, Add
		err = s.addVolumesToProtectedStorageGroup(ctx, reqID, symID, localProtectionGroupID, remoteSymID, remoteProtectionGroupID, false, vol.VolumeID, pmaxClient)
		if err != nil {
			return nil, err
		}
	}
	if isSGUnprotected {
		// gate degraded-mode on confirmed remote unreachability.
		// Two-stage approach avoids silent mis-configuration fallback:
		//   Stage 1 — Pre-flight Metro state check BEFORE calling ProtectStorageGroup.
		//     If the remote array is already known (or confirmed) unreachable, skip
		//     the 30-second ProtectStorageGroup timeout and enter degraded mode
		//     immediately. This also handles cases where Unisphere wraps network
		//     errors in HTTP 4xx/5xx status codes that isConnectivityError cannot
		//     classify (by using the siteStateTracker as the authoritative signal).
		//   Stage 2 — If pre-flight shows remote is reachable, call ProtectStorageGroup.
		//     If it then fails, gate on isConnectivityError OR a state-tracker update
		//     (covers race-condition: remote became unreachable between stage 1 and 2).
		//   Hard failures (wrong RDF config, credentials, capacity) fall through to the
		//   rollback+error path so the operator is immediately alerted.

		remoteUnreachable := false
		if repMode == Metro && s.isMetroSiteFailureHandlingEnabled() {
			if err := s.logMetroStateCheck(ctx, "CreateVolume-preflight", symID, remoteSymID, localRDFGrpNo, remoteRDFGrpNo); err != nil {
				return nil, err
			}
			remoteUnreachable = s.siteStateTracker.GetState(remoteSymID) == symmetrix.SiteUnreachable
			if remoteUnreachable {
				csmlog.WithContext(ctx).Warnf("createMetroVolume: pre-flight state check confirms remote array %s unreachable; entering degraded mode for volume %s",
					remoteSymID, vol.VolumeID)
			}
		}

		if !remoteUnreachable {
			// If the required SG is still unprotected, protect the local SG with RDF info
			// If valid RDF group is supplied this will create a remote SG, a RDF pair and add the vol in respective SG created
			err := s.ProtectStorageGroup(ctx, symID, remoteSymID, localProtectionGroupID, remoteProtectionGroupID, "", localRDFGrpNo, repMode, vol.VolumeID, reqID, bias == "true", pmaxClient)
			if err != nil {
				// After ProtectStorageGroup failure: re-check site state (covers the
				// race where remote became unreachable between the pre-flight check
				// and the actual Unisphere call), and also check isConnectivityError
				// for pure-TCP errors that aren't reflected in the state tracker yet.
				if repMode == Metro && s.isMetroSiteFailureHandlingEnabled() &&
					(isConnectivityError(err) || s.siteStateTracker.GetState(remoteSymID) == symmetrix.SiteUnreachable) {
					csmlog.WithContext(ctx).Warnf("createMetroVolume: ProtectStorageGroup failed for volume %s (remote %s unreachable); entering degraded mode. Error: %v",
						vol.VolumeID, remoteSymID, err)
					remoteUnreachable = true
				} else {
					// Hard failure: non-connectivity error (misconfiguration, bad
					// credentials, wrong RDF group, etc.) — return to CO immediately.
					csmlog.WithContext(ctx).Errorf("Proceeding to remove volume from protected storage group as rollback")
					// Remove volume from protected storage group as a rollback
					// The device could be just a TDEV and can make RDF unmanageable due to slow u4p response
					_, er := pmaxClient.RemoveVolumesFromStorageGroup(ctx, symID, localProtectionGroupID, true, vol.VolumeID)
					if er != nil {
						csmlog.WithContext(ctx).Errorf("Error removing volume %s from protected SG %s with error: %s", vol.VolumeID, localProtectionGroupID, er.Error())
					}
					return nil, err
				}
			}
		}

		if remoteUnreachable {
			// Emit K8s event for degraded-state entry (AC-007).
			s.emitMetroEvent(metroEventTypeWarning, "MetroDegradedStateEntry",
				"Volume %s provisioned in degraded mode: remote array %s unreachable. Metro re-pairing queued for automatic reconciliation.",
				vol.VolumeID, remoteSymID)
			// Remove the volume from the protected SG so it lands in the
			// regular local SG.  Ignore removal errors — we still want to
			// return the local volume to the CO.
			_, removeErr := pmaxClient.RemoveVolumesFromStorageGroup(ctx, symID, localProtectionGroupID, true, vol.VolumeID)
			if removeErr != nil {
				csmlog.WithContext(ctx).Warnf("createMetroVolume: error removing volume from protected SG during degraded-mode fallback: %v", removeErr)
			}
			// Queue an OpMetroPairing deferred operation so that the Metro
			// link is re-established when the remote array recovers.
			// Store all information required to complete provisioning:
			// remote SRP/SLO, remote RDF group, remote SG, volume properties,
			// and idempotency data (Issue 2 fix).
			localVolHandle := fmt.Sprintf("%s-%s:%s-%s:%s", volumeIdentifier, symID, remoteSymID, vol.VolumeID, "")
			if _, deferErr := s.deferOperation(ctx, symmetrix.DeferredOperation{
				OperationType:          symmetrix.OpMetroPairing,
				VolumeID:               localVolHandle,
				ArrayID:                remoteSymID,
				RDFGroupNo:             localRDFGrpNo,
				RemoteRDFGroupNo:       remoteRDFGrpNo,
				StorageGroupName:       localProtectionGroupID,
				RemoteStorageGroupName: remoteProtectionGroupID,
				RemoteSRP:              remoteSRPID,
				RemoteServiceLevel:     remoteServiceLevel,
				VolumeCapacity:         vol.CapacityGB,
				RequiredCylinders:      int(vol.CapacityCYL),
				VolumeName:             volumeName,
				Namespace:              namespace,
				ReplicationMode:        repMode,
				LocalSymID:             symID,
				DriverName:             s.driverName,
				InstanceUID:            s.instanceUID,
			}); deferErr != nil {
				// Do not return success if durable deferred operation creation fails.
				// Roll back the local volume and fail CreateVolume.
				csmlog.WithContext(ctx).Errorf("createMetroVolume: could not queue Metro re-pairing for %s: %v — rolling back local volume", vol.VolumeID, deferErr)
				deleteErr := pmaxClient.DeleteVolume(ctx, symID, vol.VolumeID)
				if deleteErr != nil {
					csmlog.WithContext(ctx).Errorf("createMetroVolume: failed to rollback local volume %s: %v", vol.VolumeID, deleteErr)
				}
				return nil, status.Errorf(codes.Internal, "Failed to queue Metro re-pairing operation: %v. Local volume rolled back.", deferErr)
			}
			// Build a degraded-mode response (local volume only, no remote).
			vol.VolumeID = localVolHandle
			volResp := s.getCSIVolume(vol)
			volResp.ContentSource = contentSource
			attributes := map[string]string{
				ServiceLevelParam: serviceLevel,
				StoragePoolParam:  storagePoolID,
				path.Join(s.opts.ReplicationContextPrefix, SymmetrixIDParam): symID,
				ArrayIDVolumeAttribute: symID,
				CapacityGB:             fmt.Sprintf("%.2f", vol.CapacityGB),
				ContentSource:          volContent,
				StorageGroup:           storageGroupName,
				"CreationTime":         time.Now().Format("20060102150405"),
			}
			// Include replication context so the CO can track that this was
			// originally a Metro request (remote may be filled once recovered).
			addReplicationParamsToVolumeAttributes(attributes, s.opts.ReplicationContextPrefix, remoteSymID, repMode, "", localRDFGrpNo, remoteRDFGrpNo)
			volResp.VolumeContext = attributes
			return &csi.CreateVolumeResponse{Volume: volResp}, nil
		}
	}

	remoteVolumeID, _, err := s.GetRemoteVolumeID(ctx, symID, localRDFGrpNo, vol.VolumeID, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("Failed to fetch remote volume details: %s", err.Error())
		return nil, err
	}
	// RESET SRP of Protected SG on remote array
	r2PSG, err := pmaxClient.GetStorageGroup(ctx, remoteSymID, remoteProtectionGroupID)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("Failed to fetch remote PSG details: %s", err.Error())
		return nil, status.Errorf(codes.Internal, "Failed to fetch remote PSG details %s", err.Error())
	}
	if r2PSG.SRP != "" && r2PSG.SRP != "NONE" {
		resetSRPPayload := &types.UpdateStorageGroupPayload{
			EditStorageGroupActionParam: types.EditStorageGroupActionParam{
				EditStorageGroupSRPParam: &types.EditStorageGroupSRPParam{
					SRPID: "NONE",
				},
			},
			ExecutionOption: types.ExecutionOptionSynchronous,
		}
		err = pmaxClient.UpdateStorageGroupS(ctx, remoteSymID, remoteProtectionGroupID, resetSRPPayload)
		if err != nil {
			csmlog.WithContext(ctx).Errorf("Failed to Update Remote SG SRP to NONE: %s", err.Error())
			return nil, status.Errorf(codes.Internal, "Failed to Update Remote SG SRP to NONE: %s", err.Error())
		}
	}
	// Add this volume to remote Storage group with service levels
	err = pmaxClient.AddVolumesToStorageGroupS(ctx, remoteSymID, remoteStorageGroupName, true, remoteVolumeID)
	if err != nil {
		csmlog.WithContext(ctx).Error(fmt.Sprintf("Could not add volume in SG on R2: %s: %s", remoteVolumeID, err.Error()))
		return nil, status.Errorf(codes.Internal, "Could not add volume in SG on R2: %s: %s", remoteVolumeID, err.Error())
	}
	if err := s.syncRemoteVolumeIdentifierWithRetry(ctx, remoteSymID, remoteVolumeID, vol.VolumeIdentifier, pmaxClient); err != nil {
		csmlog.WithContext(ctx).Errorf("Failed to synchronize remote volume identifier during Metro volume creation: %s", err.Error())
		return nil, err
	}

	// If volume content source is specified, initiate no_copy to newly created volume
	if contentSource != nil {
		if srcSnapID != "" {
			err = s.LinkSRDFVolToSnapshot(ctx, reqID, symID, srcVol.VolumeID, snapID, localProtectionGroupID, localRDFGrpNo, vol, bias, true, pmaxClient)
			if err != nil {
				return nil, err
			}
		} else if srcVolID != "" {
			// Check if the array is V4 or above
			isV4 := s.isV4OrAbove(ctx, symID, pmaxClient)
			if isV4 {
				// V4 and above, use clone with "establish_terminate" option
				err = s.LinkSRDFCloneVolume(ctx, reqID, symID, srcVol, vol, localProtectionGroupID, localRDFGrpNo, "false", pmaxClient)
				if err != nil {
					return nil, status.Errorf(codes.Internal, "Failed to create SRDF volume from volume (%s)", err.Error())
				}
			} else {
				// V3 or below, use legacy SnapVx clone
				tmpSnapID := fmt.Sprintf("%s%s-%d", TempSnap, s.getClusterPrefix(), time.Now().Nanosecond())
				err = s.LinkSRDFVolToVolume(ctx, reqID, symID, srcVol, vol, tmpSnapID, localProtectionGroupID, localRDFGrpNo, "false", false, pmaxClient)
				if err != nil {
					return nil, status.Errorf(codes.Internal, "Failed to create SRDF volume from volume (%s)", err.Error())
				}
			}
		}
	}

	// Formulate the return response
	vol.VolumeID = fmt.Sprintf("%s-%s:%s-%s:%s", volumeIdentifier, symID, remoteSymID, vol.VolumeID, remoteVolumeID)
	volResp := s.getCSIVolume(vol)
	volResp.ContentSource = contentSource
	// Set the volume context
	attributes := map[string]string{
		ServiceLevelParam: serviceLevel,
		StoragePoolParam:  storagePoolID,
		path.Join(s.opts.ReplicationContextPrefix, SymmetrixIDParam): symID,
		ArrayIDVolumeAttribute: symID,
		CapacityGB:             fmt.Sprintf("%.2f", vol.CapacityGB),
		ContentSource:          volContent,
		StorageGroup:           storageGroupName,
		// Format the time output
		"CreationTime": time.Now().Format("20060102150405"),
	}
	addReplicationParamsToVolumeAttributes(attributes, s.opts.ReplicationContextPrefix, remoteSymID, repMode, remoteVolumeID, localRDFGrpNo, remoteRDFGrpNo)
	attributes[path.Join(s.opts.ReplicationContextPrefix, RemoteVolumeIDParam)] = remoteVolumeID

	volResp.VolumeContext = attributes
	// For Metro volumes, build topology that includes both local and remote arrays
	// so the PV's node affinity allows scheduling on nodes at either site
	volResp.AccessibleTopology = s.buildMetroAccessibleTopology(accessibility, symID, remoteSymID)
	csiResp := &csi.CreateVolumeResponse{
		Volume: volResp,
	}
	csmlog.WithFields(fields).Infof("Created volume with ID: %s", volResp.VolumeId)
	return csiResp, nil
}

func (s *service) LinkSRDFVolToVolume(ctx context.Context, reqID, symID string, vol, tgtVol *types.Volume, snapID, localProtectionGroupID, localRDFGrpNo string, bias string, isCopy bool, pmaxClient pmax.Pmax) error {
	// Create a snapshot from the Source
	// Set max 1 hr lifetime for the temporary snapshot
	csmlog.WithContext(ctx).Debugf("Creating snapshot %s on %s and linking it to %s", snapID, vol.VolumeID, tgtVol.VolumeID)
	var TTL int64 = 1
	snapInfo, err := s.CreateSnapshotFromVolume(ctx, symID, vol, snapID, TTL, reqID, pmaxClient)
	if err != nil {
		if strings.Contains(err.Error(), "The maximum number of sessions has been exceeded for the specified Source device") {
			return status.Errorf(codes.FailedPrecondition, "Failed to create snapshot: %s", err.Error())
		}
		return err
	}
	// Link the Target to the created snapshot
	err = s.LinkSRDFVolToSnapshot(ctx, reqID, symID, vol.VolumeID, snapID, localProtectionGroupID, localRDFGrpNo, tgtVol, bias, isCopy, pmaxClient)
	if err != nil {
		return err
	}
	// Push the temporary snapshot created for cleanup
	var cleanReq snapCleanupRequest
	cleanReq.snapshotID = snapInfo.SnapshotName
	cleanReq.symmetrixID = symID
	cleanReq.volumeID = vol.VolumeID
	cleanReq.requestID = reqID
	s.snapCleaner.requestCleanup(&cleanReq)
	return nil
}

func (s *service) LinkSRDFVolToSnapshot(ctx context.Context, reqID, symID, srcVolID, snapID, localProtectionGroupID, localRDFGrpNo string, tgtVol *types.Volume, bias string, isCopy bool, pmaxClient pmax.Pmax) error {
	// Take lock on SG
	var lockHandle string
	lockHandle = fmt.Sprintf("%s%s", localProtectionGroupID, symID)
	lockNum, err := requestLockFunc(lockHandle, reqID)
	if err != nil {
		return err
	}
	defer releaseLockFunc(lockHandle, reqID, lockNum)
	bbias, _ := strconv.ParseBool(bias)
	if !tgtVol.SnapTarget {
		// Unlink all previous targets from this snapshot if the link is in defined state
		err := s.UnlinkTargets(ctx, symID, srcVolID, pmaxClient)
		if err != nil {
			return status.Errorf(codes.Internal, "Failed unlink existing target from snapshot (%s)", err.Error())
		}
		// before linking snapshot, we need to suspend the protected storage group
		err = suspend(ctx, symID, localProtectionGroupID, localRDFGrpNo, pmaxClient)
		if err != nil {
			csmlog.WithContext(ctx).Errorf("suspend failed for (%s) err: %s", localProtectionGroupID, err.Error())
			return status.Errorf(codes.Internal, "Failed to create volume from snapshot (%s)", err.Error())
		}
		err = s.LinkVolumeToSnapshot(ctx, symID, srcVolID, tgtVol.VolumeID, snapID, reqID, isCopy, pmaxClient)
		if err != nil {
			return status.Errorf(codes.Internal, "Failed to create volume from snapshot (%s)", err.Error())
		}
	}
	err = establish(ctx, symID, localProtectionGroupID, localRDFGrpNo, bbias, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("establish failed for (%s) err: %s", localProtectionGroupID, err.Error())
		return status.Errorf(codes.Internal, "Failed to create volume from snapshot (%s)", err.Error())
	}
	return nil
}

func addReplicationParamsToVolumeAttributes(attributes map[string]string, prefix, remoteSymID, repMode, remoteVolID, localRDFGrpNo, remoteRDFGrpNo string) {
	attributes[path.Join(prefix, RemoteSymIDParam)] = remoteSymID
	attributes[path.Join(prefix, ReplicationModeParam)] = repMode
	attributes[path.Join(prefix, RemoteVolumeIDParam)] = remoteVolID
	attributes[path.Join(prefix, LocalRDFGroupParam)] = localRDFGrpNo
	attributes[path.Join(prefix, RemoteRDFGroupParam)] = remoteRDFGrpNo
}

// buildMetroAccessibleTopology constructs the AccessibleTopology for Metro volumes.
// For Metro volumes, the volume is accessible from both sites, so we need to include
// topology entries for both the local (R1) and remote (R2) arrays.
//
// This function creates exactly TWO topology entries (one per site) that will become
// separate nodeSelectorTerms in the PV's node affinity. Each term contains:
// - The array-specific base key (e.g., csi-powermax.dellemc.com/000120001647)
// - The array-specific protocol key (e.g., csi-powermax.dellemc.com/000120001647.iscsi)
// - The site label from the array configuration (e.g., topology.kubernetes.io/site: site1)
//
// The resulting PV node affinity will allow scheduling on nodes at EITHER site (OR logic),
// where each site requires its own array connectivity (AND logic within each term).
func (s *service) buildMetroAccessibleTopology(accessibility *csi.TopologyRequirement, localSymID, remoteSymID string) []*csi.Topology {
	if accessibility == nil || len(accessibility.Preferred) == 0 {
		return nil
	}

	localCfg, localOk := s.opts.StorageArrays[localSymID]
	remoteCfg, remoteOk := s.opts.StorageArrays[remoteSymID]

	// If either array doesn't have labels configured, fall back to the original behavior
	if !localOk || !remoteOk || len(localCfg.Labels) == 0 || len(remoteCfg.Labels) == 0 {
		return accessibility.Preferred
	}

	driverName := s.getDriverName()
	localArrayKeyPrefix := driverName + "/" + localSymID

	// Extract protocol suffix from the request topology by looking for keys like
	// "csi-powermax.dellemc.com/000120001647.iscsi" or "csi-powermax.dellemc.com/000120001647.fc"
	var protocolSuffix string
	for _, reqTopo := range accessibility.Preferred {
		for k := range reqTopo.Segments {
			// Look for keys that start with the local array prefix and have a protocol suffix
			if strings.HasPrefix(k, localArrayKeyPrefix+".") {
				// Extract the protocol part (e.g., ".iscsi", ".fc", ".nvmetcp")
				protocolSuffix = k[len(localArrayKeyPrefix):]
				break
			}
		}
		if protocolSuffix != "" {
			break
		}
	}

	// Build exactly two topology entries - one for each site
	topologies := make([]*csi.Topology, 0, 2)

	// Create topology for local array (R1/site1)
	localTopo := &csi.Topology{
		Segments: make(map[string]string),
	}
	// Add base array key
	localTopo.Segments[driverName+"/"+localSymID] = driverName
	// Add protocol-specific key if we found one
	if protocolSuffix != "" {
		localTopo.Segments[driverName+"/"+localSymID+protocolSuffix] = driverName
	}
	// Add site labels from local array config
	for labelKey, labelVal := range localCfg.Labels {
		localTopo.Segments[labelKey] = labelVal.(string)
	}
	topologies = append(topologies, localTopo)

	// Create topology for remote array (R2/site2)
	remoteTopo := &csi.Topology{
		Segments: make(map[string]string),
	}
	// Add base array key
	remoteTopo.Segments[driverName+"/"+remoteSymID] = driverName
	// Add protocol-specific key if we found one (assume same protocol for Metro pair)
	if protocolSuffix != "" {
		remoteTopo.Segments[driverName+"/"+remoteSymID+protocolSuffix] = driverName
	}
	// Add site labels from remote array config
	for labelKey, labelVal := range remoteCfg.Labels {
		remoteTopo.Segments[labelKey] = labelVal.(string)
	}
	topologies = append(topologies, remoteTopo)

	return topologies
}

// Wrapper around RequestLock for use in unit testing to avoid
// the need to start the lock request queue processer.
var requestLockFunc = func(lockHandle, reqID string) (int, error) {
	return RequestLock(lockHandle, reqID)
}

// Wrapper around ReleaseLock for use in unit testing to avoid
// the need to start the lock request queue processer.
var releaseLockFunc = func(lockHandle, reqID string, lockNum int) {
	ReleaseLock(lockHandle, reqID, lockNum)
}

func (s *service) getOrCreateProtectedStorageGroup(ctx context.Context, symID, localProtectionGroupID, _, localRDFGrpNo, repMode, reqID string, pmaxClient pmax.Pmax) (*types.RDFStorageGroup, error) {
	var lockHandle string
	lockHandle = fmt.Sprintf("%s%s", localProtectionGroupID, symID)
	lockNum, err := requestLockFunc(lockHandle, reqID)
	if err != nil {
		return nil, err
	}
	defer releaseLockFunc(lockHandle, reqID, lockNum)
	sg, err := pmaxClient.GetProtectedStorageGroup(ctx, symID, localProtectionGroupID)
	if err != nil {
		if !(strings.Contains(err.Error(), cannotBeFound) || strings.Contains(err.Error(), errorNotFound)) {
			csmlog.WithContext(ctx).Errorf("GetProtectedStorageGroup failed for (%s): (%s)", localProtectionGroupID, err.Error())
			return nil, status.Errorf(codes.Internal, "GetProtectedStorageGroup failed for (%s): (%s)", localProtectionGroupID, err.Error())
		}

		// Verify the creation of new protected storage group is valid
		err = s.verifyProtectionGroupID(ctx, symID, localRDFGrpNo, repMode, pmaxClient)
		if err != nil {
			csmlog.WithContext(ctx).Errorf("VerifyProtectionGroupID failed:(%s)", err.Error())
			return nil, status.Errorf(codes.Internal, "VerifyProtectionGroupID failed:(%s)", err.Error())
		}
		// this SG is valid, new and will need protection if working in replication mode
		// Create protected SG
		_, err := pmaxClient.CreateStorageGroup(ctx, symID, localProtectionGroupID, "None", "", false, nil)
		if err != nil {
			csmlog.WithContext(ctx).Errorf("Error creating protected storage group (%s): (%s)", localProtectionGroupID, err.Error())
			return nil, status.Errorf(codes.Internal, "Error creating protected storage group (%s): (%s)", localProtectionGroupID, err.Error())
		}
	}
	return sg, nil
}

// verifyProtectionGroupID verifies the ProtectionGroupID's uniqueness w.r.t the srdf mode
// For metro mode, one srdf group can have rdf pairing from many namespace
// For sync mode, one srdf group can have rdf pairing from many namespaces
// For async mode, one srdf group can only have rdf pairing from one namespace
// In async rdf mode there should be One to One correspondence between namespace and srdf group
func (s *service) verifyProtectionGroupID(ctx context.Context, symID, localRdfGrpNo, repMode string, pmaxClient pmax.Pmax) error {
	sgList, err := pmaxClient.GetStorageGroupIDList(ctx, symID, "", false)
	if err != nil {
		return err
	}
	for _, value := range sgList.StorageGroupIDs {
		// Is it trying to create more than one SG in async mode for one rdf group
		if (repMode == Async) &&
			(strings.Contains(value, "-"+localRdfGrpNo+"-"+Async) || strings.Contains(value, "-"+localRdfGrpNo+"-"+Sync) || strings.Contains(value, "-"+localRdfGrpNo+"-"+Metro)) {
			return fmt.Errorf("RDF group (%s) is already a part of ReplicationGroup (%s) in Sync/Async/Metro mode", localRdfGrpNo, value)
		}

		// Is it trying to create a SG with a rdf group which is already used in Async/Metro mode
		if repMode == Sync && (strings.Contains(value, "-"+localRdfGrpNo+"-"+Async) || strings.Contains(value, "-"+localRdfGrpNo+"-"+Metro)) {
			return fmt.Errorf("RDF group (%s) is already part of another Async/Metro mode ReplicationGroup (%s)", localRdfGrpNo, value)
		}

		// Is it trying to create a SG with a rdf group which is already used in Async/Sync mode
		if repMode == Metro && (strings.Contains(value, "-"+localRdfGrpNo+"-"+Async) || strings.Contains(value, "-"+localRdfGrpNo+"-"+Sync)) {
			return fmt.Errorf("RDF group (%s) is already part of another Async/Sync mode ReplicationGroup (%s)", localRdfGrpNo, value)
		}
	}
	return nil
}

// validateVolSize uses the CapacityRange range params to determine what size
// volume to create, and returns an error if volume size would be greater than
// the given limit. Returned size is in number of cylinders
func (s *service) validateVolSize(ctx context.Context, cr *csi.CapacityRange, symmetrixID, storagePoolID string, pmaxClient pmax.Pmax) (int, error) {
	var minSizeBytes, maxSizeBytes int64
	minSizeBytes = cr.GetRequiredBytes()
	maxSizeBytes = cr.GetLimitBytes()

	if minSizeBytes < 0 || maxSizeBytes < 0 {
		return 0, status.Errorf(
			codes.OutOfRange,
			"bad capacity: requested volume size %d bytes and limit size %d bytes must not be negative", minSizeBytes, maxSizeBytes,
		)
	}

	if minSizeBytes == 0 {
		minSizeBytes = DefaultVolumeSizeBytes
	}

	var maxAvailBytes int64 = MaxVolumeSizeBytes
	if symmetrixID != "" && storagePoolID != "" {
		// Normal path
		srp, fba, ckd, err := s.getStoragePoolCapacities(ctx, symmetrixID, storagePoolID, pmaxClient)
		if err != nil {
			return 0, err
		}
		if srp != nil {
			totalSrpCapInGB := srp.UsableTotInTB * 1024.0
			usedSrpCapInGB := srp.UsableUsedInTB * 1024.0
			remainingCapInGB := totalSrpCapInGB - usedSrpCapInGB
			// maxAvailBytes is the remaining capacity in bytes
			maxAvailBytes = int64(remainingCapInGB) * 1024 * 1024 * 1024
			csmlog.WithContext(ctx).Infof("totalSrcCapInGB %f usedSrpCapInGB %f remainingCapInGB %f maxAvailBytes %d",
				totalSrpCapInGB, usedSrpCapInGB, remainingCapInGB, maxAvailBytes)
		} else if (fba != nil) || (ckd != nil) {
			var totalCkdCapInGB float64
			var usedCkdCapInGB float64
			var totalFbaCapInGB float64
			var usedFbaCapInGB float64
			if ckd != nil {
				totalCkdCapInGB = ckd.Provisioned.UsableTotInTB * 1024.0
				usedCkdCapInGB = ckd.Provisioned.UsableUsedInTB * 1024.0
			}

			if fba != nil {
				totalFbaCapInGB = fba.Provisioned.UsableTotInTB * 1024.0
				usedFbaCapInGB = fba.Provisioned.UsableUsedInTB * 1024.0
			}
			totalSrpCapInGB := totalFbaCapInGB + totalCkdCapInGB
			usedSrpCapInGB := usedFbaCapInGB + usedCkdCapInGB
			remainingCapInGB := totalSrpCapInGB - usedSrpCapInGB
			// maxAvailBytes is the remaining capacity in bytes
			maxAvailBytes = int64(remainingCapInGB) * 1024 * 1024 * 1024
			csmlog.WithContext(ctx).Infof("totalSrcCapInGB %f usedSrpCapInGB %f remainingCapInGB %f maxAvailBytes %d",
				totalSrpCapInGB, usedSrpCapInGB, remainingCapInGB, maxAvailBytes)
		}
	}
	if maxSizeBytes == 0 {
		maxSizeBytes = maxAvailBytes
	}

	if maxSizeBytes > maxAvailBytes {
		return 0, status.Errorf(
			codes.OutOfRange,
			"bad capacity: requested maximum size %d bytes is greater than the maximum available capacity %d bytes", maxSizeBytes, maxAvailBytes,
		)
	}
	if minSizeBytes > maxAvailBytes {
		return 0, status.Errorf(
			codes.OutOfRange,
			"bad capacity: requested minimum size %d bytes is greater than the maximum available capacity %d bytes", minSizeBytes, maxAvailBytes,
		)
	}
	if minSizeBytes < MinVolumeSizeBytes {
		csmlog.WithContext(ctx).Warnf("bad capacity: requested size %d bytes is less than the minimum volume size %d bytes supported by PowerMax..", minSizeBytes, MinVolumeSizeBytes)
		csmlog.WithContext(ctx).Warnf("Proceeding with minimum volume size supported by PowerMax Array ......")
		minSizeBytes = MinVolumeSizeBytes
	}
	if maxSizeBytes < minSizeBytes {
		return 0, status.Errorf(
			codes.OutOfRange,
			"bad capacity: requested maximum size %d bytes is less than the requested minimum size %d bytes", maxSizeBytes, minSizeBytes,
		)
	}
	minNumberOfCylinders := int(minSizeBytes / cylinderSizeInBytes)
	var numOfCylinders int
	if minSizeBytes%cylinderSizeInBytes > 0 {
		numOfCylinders = minNumberOfCylinders + 1
	} else {
		numOfCylinders = minNumberOfCylinders
	}
	sizeInBytes := int64(numOfCylinders * cylinderSizeInBytes)
	if sizeInBytes > maxSizeBytes {
		return 0, status.Errorf(
			codes.OutOfRange,
			"bad capacity: size %d bytes exceeds limit size %d bytes", sizeInBytes, maxSizeBytes,
		)
	}
	return numOfCylinders, nil
}

// Validates Storage Pool IDs, keeps a cache. The cache entries are only  valid for
// the StoragePoolCacheDuration period, after that they are rechecked.
func (s *service) validateStoragePoolID(ctx context.Context, symmetrixID string, storagePoolID string, pmaxClient pmax.Pmax) error {
	if storagePoolID == "" {
		return fmt.Errorf("A valid SRP parameter is required")
	}
	s.cacheMutex.Lock()
	defer s.cacheMutex.Unlock()

	cache := getPmaxCache(symmetrixID)

	if !cache.knownStoragePools[storagePoolID].IsZero() {
		storagePoolTimeStamp := cache.knownStoragePools[storagePoolID]
		if time.Now().Sub(storagePoolTimeStamp) < s.storagePoolCacheDuration {
			// We have a valid cache entry.
			return nil
		}
	}
	list, err := pmaxClient.GetStoragePoolList(ctx, symmetrixID)
	if err != nil {
		return err
	}
	for _, value := range list.StoragePoolIDs {
		if storagePoolID == value {
			// Make a cache entry and record the timestamp when created
			cache.knownStoragePools[value] = time.Now()
			return nil
		}
	}
	return status.Errorf(codes.InvalidArgument, "Storage Pool %s not found", storagePoolID)
}

// Only used for testing
func (s *service) setStoragePoolCacheDuration(duration time.Duration) {
	s.storagePoolCacheDuration = duration
}

func truncateString(str string, maxLength int) string {
	truncatedString := str
	newLength := 0
	if len(str) > maxLength {
		if maxLength%2 != 0 {
			newLength = len(str) - maxLength/2 - 1
		} else {
			newLength = len(str) - maxLength/2
		}
		truncatedString = str[0:maxLength/2] + str[newLength:]
	}
	return truncatedString
}

func splitFibreChannelInitiatorID(initiatorID string) (string, string, string, error) {
	initElements := strings.Split(initiatorID, ":")
	initiator := ""
	dir := ""
	dirPort := ""
	if len(initElements) == 3 {
		dir = initElements[0]
		dirPort = initElements[0] + ":" + initElements[1]
		initiator = initElements[2]
	} else {
		return "", "", "", fmt.Errorf("Failed to parse the initiator ID - %s", initiatorID)
	}
	return dir, dirPort, initiator, nil
}

// Create a CSI VolumeId from component parts.
func (s *service) createCSIVolumeID(_, volumeName, symID, devID string) string {
	// return fmt.Sprintf("%s-%s-%s-%s", volumePrefix, volumeName, symID, devID)
	return fmt.Sprintf("%s%s-%s-%s-%s", CsiVolumePrefix, s.getClusterPrefix(), volumeName, symID, devID)
}

// parseCsiID returns the VolumeName, Array ID, and Device ID given the CSI ID.
// The last 19 characters of the CSI volume ID are special:
//
//	     A dash '-', followed by 12 digits of array serial number, followed by a dash, followed by 5 digits of array device id.
//		That's 19 characters total on the right end.
//
// Also an error returned if mal-formatted.
func (s *service) parseCsiID(csiID string) (
	volName string, arrayID string, devID string, remoteSymID, remoteVolID string, err error,
) {
	if csiID == "" {
		err = fmt.Errorf("A Volume ID is required for the request")
		return volName, arrayID, devID, remoteSymID, remoteVolID, err
	}
	// get the Device ID and Array ID
	idComponents := strings.Split(csiID, "-")
	// Protect against mal-formed component
	numOfIDComponents := len(idComponents)
	if numOfIDComponents < 3 {
		// Not well-formed
		err = fmt.Errorf("The CSI ID %s is not formed correctly", csiID)
		return volName, arrayID, devID, remoteSymID, remoteVolID, err
	}
	// check for file system and non FS, format:
	// fS:     csi-ABC-pmax-448c258b72-ns1-nsx-000120000549-649112ce-742b-b93a-abcd-026048200208
	// non-fs: csi-ABC-pmax-260602731A-ns1-nsx-000120000548-011AB
	lastElem := idComponents[numOfIDComponents-1]
	scndLastElem := idComponents[numOfIDComponents-2]
	// Device ID is the last token
	devID = lastElem
	// Array ID is the second to last token
	arrayID = scndLastElem
	if len(lastElem) > 5 && len(scndLastElem) < 12 {
		// devID is fsID; this layout requires at least 6 dash-separated
		// components. Guard against a malformed handle that happens to
		// satisfy the length heuristics but has too few components, which
		// would otherwise index the slice out of range (reject a malformed
		// volume-to-array binding rather than panic).
		if numOfIDComponents < 6 {
			err = fmt.Errorf("the CSI ID %s is not formed correctly", csiID)
			return volName, arrayID, devID, remoteSymID, remoteVolID, err
		}
		// devID is fsID
		devID = strings.Join(idComponents[numOfIDComponents-5:], "-")
		arrayID = idComponents[numOfIDComponents-6]
	}
	// The two here is for two dashes - one at front of array ID and one between the Array ID and Device ID
	lengthOfTrailer := len(devID) + len(arrayID) + 2
	length := len(csiID)
	if length <= lengthOfTrailer+2 {
		// Not well formed...
		err = fmt.Errorf("The CSI ID %s is not formed correctly", csiID)
		return volName, arrayID, devID, remoteSymID, remoteVolID, err
	}
	volName = csiID[0 : length-lengthOfTrailer]

	// Check if the symID and devID has remoteInfo
	if strings.Contains(arrayID, ":") {
		arrays := strings.Split(arrayID, ":")
		arrayID = arrays[0]
		remoteSymID = arrays[1]
		vols := strings.Split(devID, ":")
		// A metro volume ID must have both a local and a remote device
		// separated by ':'. If the array component is colon-separated but
		// the device component is not (or is otherwise malformed), reject
		// the ID here rather than panicking on the vols[1] index access below.
		if len(vols) != 2 {
			err = fmt.Errorf("The CSI ID %s is not formed correctly", csiID)
			return volName, arrayID, devID, remoteSymID, remoteVolID, err
		}
		devID = vols[0]
		remoteVolID = vols[1]
	}
	return volName, arrayID, devID, remoteSymID, remoteVolID, err
}

func isExpectedFileSystemLookupError(err error) bool {
	return types.IsNotFoundError(err) ||
		strings.Contains(err.Error(), cannotBeFound) ||
		strings.Contains(err.Error(), fileSystemUnsupported)
}

func (s *service) DeleteVolume(
	ctx context.Context,
	req *csi.DeleteVolumeRequest) (
	*csi.DeleteVolumeResponse, error,
) {
	start := time.Now()
	defer func() {
		csmlog.WithContext(ctx).WithFields(csmlog.Fields{
			csmlog.FieldOperation: "DeleteVolume",
			csmlog.FieldProtocol:  s.opts.TransportProtocol,
		}).TrackDuration(start).Infof("DeleteVolume completed")
	}()
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "DeleteVolume",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("DeleteVolume called")

	id := req.GetVolumeId()
	volName, symID, devID, remoteSymID, remDevID, err := s.parseCsiID(id)
	if err != nil {
		// We couldn't comprehend the identifier.
		// Per CSI spec, DeleteVolume must be idempotent and return success for invalid IDs
		csmlog.WithContext(ctx).Info("Could not parse CSI VolumeId: " + id + " - assuming already deleted (idempotent)")
		return &csi.DeleteVolumeResponse{}, nil
	}
	pmaxClient, err := s.GetPowerMaxClient(symID, remoteSymID)
	if err != nil {
		// Array not found - cannot proceed with deletion, return success for idempotency
		csmlog.WithContext(ctx).Info("Array not found for volume " + id + " - returning success (idempotent)")
		return &csi.DeleteVolumeResponse{}, nil
	}
	volumeID := volumeIDType(id)
	if err := volumeID.checkAndUpdatePendingState(&controllerPendingState); err != nil {
		return nil, err
	}
	defer volumeID.clearPending(&controllerPendingState)

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}

	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		csmlog.WithContext(ctx).Error("Failed to probe with erro: " + err.Error())
		return nil, err
	}
	// Check if devID is a non-fileSystem
	_, err = pmaxClient.GetVolumeByID(ctx, symID, devID)
	if err != nil {
		if strings.Contains(err.Error(), cannotBeFound) {
			// A filesystem volume is not returned by GetVolumeByID, so check for it
			// before treating the missing volume as an idempotent block-volume delete.
			if _, fileSystemErr := pmaxClient.GetFileSystemByID(ctx, symID, devID); fileSystemErr == nil {
				if err := s.deleteFileSystem(ctx, reqID, symID, volName, devID, id, pmaxClient); err != nil {
					return nil, err
				}
			} else if !isExpectedFileSystemLookupError(fileSystemErr) {
				return nil, status.Errorf(codes.Internal, "Could not retrieve fileSystem: (%s)", fileSystemErr.Error())
			}
			csmlog.WithContext(ctx).Info(fmt.Sprintf("DeleteVolume: Could not find volume: %s/%s so assume it's already deleted", symID, devID))
			return &csi.DeleteVolumeResponse{}, nil
		}
		csmlog.WithContext(ctx).Debugf("Error:(%s) fetching volume with ID %s", err.Error(), devID)
		csmlog.WithContext(ctx).Debugf("checking for fileSystem...")
		err := s.deleteFileSystem(ctx, reqID, symID, volName, devID, id, pmaxClient)
		if err != nil {
			return nil, err
		}
		return &csi.DeleteVolumeResponse{}, nil
	}

	// delete non-FS volumes
	err = s.deleteVolume(ctx, reqID, symID, volName, devID, id, pmaxClient)
	if err != nil {
		return nil, err
	}
	// Delete scenario for SRDF METRO volumes
	if remoteSymID != "" {
		// set volume identifier on remote volume residing on remote SymID
		_, err := pmaxClient.RenameVolume(ctx, remoteSymID, remDevID, volName)
		if err != nil {
			if strings.Contains(err.Error(), cannotBeFound) {
				// The remote volume is already deleted
				csmlog.WithContext(ctx).Infof("DeleteVolume: Could not find volume: %s/%s so assume it's already deleted", symID, devID)
				return &csi.DeleteVolumeResponse{}, nil
			}
			// Metro site-failure handling: defer device cleanup ONLY on
			// connectivity errors.  Non-connectivity errors
			// (e.g., PermissionDenied, NotFound) must bubble up immediately.
			if s.isMetroSiteFailureHandlingEnabled() && isConnectivityError(err) {
				csmlog.WithContext(ctx).Warnf("DeleteVolume: Remote array %s unreachable (connectivity error), deferring device cleanup for %s", remoteSymID, remDevID)
				if _, deferErr := s.deferOperation(ctx, symmetrix.DeferredOperation{
					OperationType: symmetrix.OpDeviceCleanup,
					VolumeID:      id,
					ArrayID:       remoteSymID,
					RDFGroupNo:    "",
				}); deferErr != nil {
					csmlog.WithContext(ctx).Errorf("DeleteVolume: Failed to defer device cleanup: %v", deferErr)
					return nil, status.Errorf(codes.Internal, "Failed to defer device cleanup: %v", deferErr)
				}
				return &csi.DeleteVolumeResponse{}, nil
			}
			return nil, status.Errorf(codes.InvalidArgument, "RenameRemoteVolume: Failed to rename volume %s %s", remDevID, err.Error())
		}
		err = s.deleteVolume(ctx, reqID, remoteSymID, volName, remDevID, id, pmaxClient)
		if err != nil {
			// Metro site-failure handling: defer ONLY on connectivity errors.
			// Other errors (NotFound, etc.) are returned immediately.
			if s.isMetroSiteFailureHandlingEnabled() && isConnectivityError(err) {
				csmlog.WithContext(ctx).Warnf("DeleteVolume: Remote delete for %s on %s failed with connectivity error, deferring: %v", remDevID, remoteSymID, err)
				if _, deferErr := s.deferOperation(ctx, symmetrix.DeferredOperation{
					OperationType: symmetrix.OpDeviceCleanup,
					VolumeID:      id,
					ArrayID:       remoteSymID,
					RDFGroupNo:    "",
				}); deferErr != nil {
					csmlog.WithContext(ctx).Errorf("DeleteVolume: Failed to defer device cleanup: %v", deferErr)
					return nil, status.Errorf(codes.Internal, "Failed to defer device cleanup: %v", deferErr)
				}
				return &csi.DeleteVolumeResponse{}, nil
			}
			return nil, err
		}
	}
	return &csi.DeleteVolumeResponse{}, nil
}

func (s *service) deleteVolume(ctx context.Context, reqID, symID, volName, devID, id string, pmaxClient pmax.Pmax) error {
	// log all parameters used in DeleteVolume call
	fields := map[string]interface{}{
		"SymmetrixID":  symID,
		"VolumeName":   volName,
		"DeviceID":     devID,
		"CSIRequestID": reqID,
	}
	csmlog.WithFields(fields).Info("Executing DeleteVolume with following fields")

	vol, err := pmaxClient.GetVolumeByID(ctx, symID, devID)
	csmlog.WithContext(ctx).Debugf("vol: %#v, error: %#v", vol, err)

	if err != nil {
		if strings.Contains(err.Error(), cannotBeFound) {
			// The volume is already deleted
			csmlog.WithContext(ctx).Info(fmt.Sprintf("DeleteVolume: Could not find volume: %s/%s so assume it's already deleted", symID, devID))
			return nil
		}
		return status.Errorf(codes.Internal, "Could not retrieve volume: (%s)", err.Error())
	}

	if !volumeIdentifiersMatch(volName, vol.VolumeIdentifier) {
		// Check if the volume was previously renamed with the deletion prefix
		// but failed to be queued for actual deletion (e.g., due to a transient error).
		// In that case, re-attempt queuing instead of assuming it's already deleted.
		expectedDelName := fmt.Sprintf("%s%s", DeletionPrefix, volName)
		if len(expectedDelName) > MaxVolIdentifierLength {
			expectedDelName = expectedDelName[:MaxVolIdentifierLength]
		}
		if deletionMarkedVolumeMatches(volName, vol.VolumeIdentifier) ||
			vol.VolumeIdentifier == expectedDelName || strings.HasSuffix(vol.VolumeIdentifier, "-"+expectedDelName) {
			csmlog.WithContext(ctx).Info(fmt.Sprintf("DeleteVolume: VolumeIdentifier %s indicates volume %s was renamed for deletion but not yet queued. Re-attempting deletion.",
				vol.VolumeIdentifier, volName))
			err = s.deletionWorker.QueueDeviceForDeletion(vol.VolumeID, vol.VolumeIdentifier, symID)
			if err != nil {
				csmlog.WithContext(ctx).Errorf("RequestSoftVolDelete (retry) failed with error - %s", err.Error())
				return status.Errorf(codes.Internal, "Failed marking volume for deletion with error (%s)", err.Error())
			}
			return nil
		}
		// This volume is already deleted or marked for deletion,
		// or volume id is an old stale identifier not matching a volume.
		// Either way idempotence calls for doing nothing and returning ok.
		csmlog.WithContext(ctx).Info(fmt.Sprintf("DeleteVolume: VolumeIdentifier %s did not match volume name %s so assume it's already deleted",
			vol.VolumeIdentifier, volName))
		return nil
	}

	// find if volume is present in any masking view
	for _, sgid := range vol.StorageGroupIDList {
		sg, err := pmaxClient.GetStorageGroup(ctx, symID, sgid)
		if err != nil || sg == nil {
			csmlog.WithContext(ctx).Error(fmt.Sprintf("DeleteVolume: could not retrieve Storage Group %s/%s", symID, sgid))
			return status.Errorf(codes.Internal, "Unable to find storage group: %s in %s", sgid, symID)
		}
		if sg.NumOfMaskingViews > 0 {
			csmlog.WithContext(ctx).Error(fmt.Sprintf("DeleteVolume: Volume %s is in use by Storage Group %s which has Masking Views",
				id, sgid))
			return status.Errorf(codes.FailedPrecondition, "Volume is in use")
		}
	}

	// Verify if volume is snapshot source
	if vol.SnapSource {
		// Execute soft delete i.e. return DeleteVolume success to the CO/k8s
		// after appending the volumeID with 'DS' tag. While appending the tag, ensure
		// that length of volume name shouldn't exceed MaxVolIdentifierLength

		var newVolName string
		// truncLen is number of characters to truncate if new volume name with DS tag exceeds
		// MaxVolIdentifierLength
		truncLen := len(volName) + len(delSrcTag) - MaxVolIdentifierLength
		if truncLen > 0 {
			// Truncate volName to fit in '-' and 'DS' tag
			volName = volName[:len(volName)-truncLen]
		}
		newVolName = fmt.Sprintf("%s-%s", volName, delSrcTag)
		vol, err = pmaxClient.RenameVolume(ctx, symID, devID, newVolName)
		if err != nil || vol == nil {
			csmlog.WithContext(ctx).Error(fmt.Sprintf("DeleteVolume: Could not rename volume %s", id))
			return status.Errorf(codes.Internal, "Failed to rename volume")
		}
		csmlog.WithContext(ctx).Infof("Soft deletion of source volume (%s) is successful", volName)
		return nil
	}
	err = s.MarkVolumeForDeletion(ctx, symID, vol, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("RequestSoftVolDelete failed with error - %s", err.Error())
		return status.Errorf(codes.Internal, "Failed marking volume for deletion with error (%s)", err.Error())
	}
	return nil
}

func (s *service) deleteFileSystem(ctx context.Context, reqID, symID, fsName, fsID, _ string, pmaxClient pmax.Pmax) error {
	// log all parameters used in DeleteVolume call
	fields := map[string]interface{}{
		"SymmetrixID":    symID,
		"fileSystemName": fsName,
		"fileSystemID":   fsID,
		"CSIRequestID":   reqID,
	}
	csmlog.WithFields(fields).Info("Executing Delete File System with following fields")

	fileSystem, err := pmaxClient.GetFileSystemByID(ctx, symID, fsID)
	csmlog.WithContext(ctx).Debugf("fileSystem: %#v, error: %#v", fileSystem, err)

	if err != nil {
		if strings.Contains(err.Error(), cannotBeFound) {
			// The volume is already deleted
			csmlog.WithContext(ctx).Info(fmt.Sprintf("DeleteVolume: Could not find file system: %s/%s so assume it's already deleted", symID, fsID))
			return nil
		}
		return status.Errorf(codes.Internal, "Could not retrieve fileSystem: (%s)", err.Error())
	}

	if fileSystem.Name != fsName {
		// This volume is already deleted or marked for deletion,
		// or volume id is an old stale identifier not matching a volume.
		// Either way idempotence calls for doing nothing and returning ok.
		csmlog.WithContext(ctx).Info(fmt.Sprintf("DeleteVolume: FileSystem name %s did not match fileSystem name %s so assume it's already deleted",
			fileSystem.Name, fsName))
		return nil
	}

	// find if file system has any NFS export
	query := types.QueryParams{fileSystemID: fsID}
	nfsExportList, err := pmaxClient.GetNFSExportList(ctx, symID, query)
	if nfsExportList.Count > 0 {
		nfsExportItem := nfsExportList.ResultList.NFSExportList[0]
		csmlog.WithContext(ctx).Errorf("DeleteVolume: file system has NFS export ID:%s/name:%s on symID: %s", nfsExportItem.ID, nfsExportItem.ID, symID)
		return status.Errorf(codes.Internal, "file system has NFS export ID:%s/name:%s on symID: %s", nfsExportItem.ID, nfsExportItem.ID, symID)
	}

	// Delete the file System as there is no NFS export
	err = file.DeleteFileSystem(ctx, symID, fsID, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("DeleteFileSystem failed with error - %s", err.Error())
		return status.Errorf(codes.Internal, "Failed deletion of File System with error (%s)", err.Error())
	}
	return nil
}

func (s *service) ControllerPublishVolume(
	ctx context.Context,
	req *csi.ControllerPublishVolumeRequest) (
	*csi.ControllerPublishVolumeResponse, error,
) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "ControllerPublishVolume",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("ControllerPublishVolume called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}

	volID := req.GetVolumeId()
	if volID == "" {
		csmlog.WithContext(ctx).Error("volume ID is required")
		return nil, status.Error(codes.InvalidArgument,
			"volume ID is required")
	}
	volumeName, symID, devID, remoteSymID, remoteVolumeID, err := s.parseCsiID(volID)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("Invalid volumeid: %s", volID)
		return nil, status.Errorf(codes.InvalidArgument, "Invalid volume id: %s", volID)
	}

	// Metro site-failure handling: proactively detect the winning array.
	// The RDF group number is available in the volume context and is used by
	// CheckMetroState to query the correct SRDF Metro group.
	if remoteSymID != "" && s.isMetroSiteFailureHandlingEnabled() {
		volCtx := req.GetVolumeContext()
		localRDFGroupNo := volCtx[path.Join(s.opts.ReplicationContextPrefix, LocalRDFGroupParam)]
		remoteRDFGroupNo := volCtx[path.Join(s.opts.ReplicationContextPrefix, RemoteRDFGroupParam)]
		if err := s.logMetroStateCheck(ctx, "ControllerPublishVolume", symID, remoteSymID, localRDFGroupNo, remoteRDFGroupNo); err != nil {
			return nil, err
		}
	}

	pmaxClient, err := s.GetPowerMaxClient(symID, remoteSymID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}

	volumeID := volumeIDType(volID)
	if err := volumeID.checkAndUpdatePendingState(&controllerPendingState); err != nil {
		return nil, err
	}
	defer volumeID.clearPending(&controllerPendingState)

	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		csmlog.WithContext(ctx).Error("Failed to probe with error: " + err.Error())
		return nil, err
	}

	versionDetails, err := s.getVersionCache().getOrFetchVersionDetails(ctx, symID, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Error("Error in getversion API " + err.Error())
		return nil, status.Errorf(codes.Internal, "Error in getVersion API: %s", err.Error())
	}
	unisphereVersion := versionDetails.Version

	return s.publishOnSelectedPath(ctx, req, pmaxClient, symID, devID, volID, volumeName, remoteSymID, remoteVolumeID, reqID, unisphereVersion)
}

func (s *service) publishVolume(ctx context.Context, publishContext map[string]string, tgtStorageGroupID, hostID, clientSymID, symID, tgtMaskingViewID, deviceID, reqID, volumeName string, accessMode *csi.VolumeCapability_AccessMode, pmaxClient pmax.Pmax, isLocal bool) (*csi.ControllerPublishVolumeResponse, error) {
	waitChan, lockChan, err := s.sgSvc.requestAddVolumeToSGMV(ctx, tgtStorageGroupID, tgtMaskingViewID, hostID, reqID, clientSymID, symID, deviceID, volumeName, accessMode)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, err
	}

	csmlog.WithContext(ctx).Infof("reqID %s devID %s volumeName %s waitChan %v lockChan %v", reqID, deviceID, volumeName, waitChan, lockChan)

	var connections []*types.MaskingViewConnection
	for done := false; !done; {
		select {
		case response := <-waitChan:
			err = response.err
			connections = response.connections
			if err != nil {
				csmlog.WithContext(ctx).Infof("Received error %s on waitChan %v reqID %s", err, waitChan, reqID)
			}
			close(waitChan)
			done = true
		case <-lockChan:
			// We own the lock, and should process the service
			s.sgSvc.runAddVolumesToSGMV(ctx, symID, tgtStorageGroupID, pmaxClient)
		}
	}

	// Return error if that was the result
	if err != nil {
		return nil, err
	}

	return s.updatePublishContext(ctx, publishContext, symID, tgtMaskingViewID, deviceID, reqID, connections, pmaxClient, isLocal)
}

// Adds the LUN_ADDRESS and SCSI target information to the PublishContext by looking at MaskingView connections.
// The connections may be optionally passed in (returned by the batching code for batched requests) or
// will be read (and retried) if necessary. GetMaskingViewConnections is an expensive call.
// The return arguments are suitable for directly passing back to the grpc called.
// This routine is careful to throw errors if it cannot come up with a valid context, because having ControllerPublish
// succeed but without valid context will only cause the NodeStage or NodePublish to fail.
func (s *service) updatePublishContext(ctx context.Context, publishContext map[string]string, symID, tgtMaskingViewID, deviceID, reqID string,
	connections []*types.MaskingViewConnection, pmaxClient pmax.Pmax, isLocal bool,
) (*csi.ControllerPublishVolumeResponse, error) {
	// If we got connections already from runAddVolumesToSGMV, see if there are any for our deviceID.
	err := errors.New("no connections")
	if len(connections) > 0 {
		count := 0
		for _, conn := range connections {
			if deviceID == conn.VolumeID {
				count++
			}
		}
		csmlog.WithContext(ctx).Infof("PublishContext found %d incoming connections for %s %s %s", count, symID, tgtMaskingViewID, deviceID)
		// If at least two connections passed from the batching code, then we're go to go without refetching the connections.
		if count >= 2 {
			err = nil
		} else {
			time.Sleep(getMVConnectionsDelay)
		}
	}

	// Getting the connections may take some time, thus the retry loop. K8S will retry if this fails.
	for retry := 0; retry < 2 && err != nil; retry++ {
		if retry > 0 {
			time.Sleep(getMVConnectionsDelay)
			csmlog.WithContext(ctx).Infof("GetMaskingViewConnections retry %d %s %s %s err: %s", retry, symID, tgtMaskingViewID, deviceID, err)
		}
		lockNum, lockErr := RequestLock(getMVLockKey(symID, tgtMaskingViewID), reqID)
		if lockErr != nil {
			return nil, status.Errorf(codes.Internal, "failed to acquire lock: %v", lockErr)
		}
		connections, err = pmaxClient.GetMaskingViewConnections(ctx, symID, tgtMaskingViewID, deviceID)
		ReleaseLock(getMVLockKey(symID, tgtMaskingViewID), reqID, lockNum)
	}
	if err != nil {
		csmlog.WithContext(ctx).Error("Could not get MV Connections: " + err.Error())
		return nil, status.Errorf(codes.Internal, "PublishContext: Could not get MV Connections: %s", tgtMaskingViewID)
	}

	// Process the connections
	lunid := ""
	dirPorts := make([]string, 0)
	for _, conn := range connections {
		if deviceID != conn.VolumeID {
			continue
		}
		if lunid == "" {
			lunid = conn.HostLUNAddress
			dirPorts = appendIfMissing(dirPorts, conn.DirectorPort)

		} else if lunid != conn.HostLUNAddress && !s.opts.IsVsphereEnabled {
			csmlog.WithContext(ctx).Infof("MV Connection: Multiple HostLUNAddress values")
			return nil, status.Error(codes.Internal, "PublishContext: MV Connection has multiple HostLUNAddress values")
		} else {
			// Add each port per entry for the volume in masking view connections
			dirPorts = appendIfMissing(dirPorts, conn.DirectorPort)
		}
	}
	if lunid == "" {
		// For vSphere RDM, connections will not exist at publish time because
		// the ESXi host has not yet discovered the LUN. The node plugin's
		// RescanAllHba() in NodeStageVolume will trigger LUN discovery and
		// AttachRDM() will map it into the VM. Build publish context from the
		// masking view's port group instead of from connections.
		if s.opts.IsVsphereEnabled {
			csmlog.WithContext(ctx).Infof("PublishContext: No connections for vSphere volume %s, building context from masking view port group", deviceID)
			mv, mvErr := pmaxClient.GetMaskingViewByID(ctx, symID, tgtMaskingViewID)
			if mvErr != nil {
				return nil, status.Errorf(codes.Internal, "PublishContext: Failed to get masking view %s: %s", tgtMaskingViewID, mvErr.Error())
			}
			pg, pgErr := pmaxClient.GetPortGroupByID(ctx, symID, mv.PortGroupID)
			if pgErr != nil {
				return nil, status.Errorf(codes.Internal, "PublishContext: Failed to get port group %s: %s", mv.PortGroupID, pgErr.Error())
			}
			for _, portKey := range pg.SymmetrixPortKey {
				dirPorts = appendIfMissing(dirPorts, fmt.Sprintf("%s:%s", portKey.DirectorID, portKey.PortID))
			}
			if len(dirPorts) == 0 {
				return nil, status.Errorf(codes.Internal, "PublishContext: Port group %s has no ports configured", mv.PortGroupID)
			}
			lunid = "0000"
		} else {
			return nil, status.Error(codes.Internal, "PublishContext: No matching connections for deviceID")
		}
	}

	portIdentifiers := ""

	for _, dirPortKey := range dirPorts {
		portIdentifier, err := s.GetPortIdentifier(ctx, symID, dirPortKey, pmaxClient)
		if err != nil {
			csmlog.WithContext(ctx).Errorf("PublishContext: Failed to fetch port details %s %s", symID, dirPortKey)
			continue
		}
		portIdentifiers += portIdentifier + ","
	}
	if portIdentifiers == "" {
		csmlog.WithContext(ctx).Errorf("PublishContext: Failed to fetch port details for %s %s which are part of masking view: %s", symID, deviceID, tgtMaskingViewID)
		return nil, status.Errorf(codes.Internal,
			"PublishContext: Failed to fetch port details for any director ports which are part of masking view: %s", tgtMaskingViewID)
	}
	// Each context key holds upto 128 characters of portIdentifiers. If one Identifier is more than
	// 128, it gets overlayed to next key.
	keyCount := len(portIdentifiers)/MaxPortIdentifierLength + 1
	for i := 1; i <= keyCount; i++ {
		var portIdentifierKey string
		if isLocal {
			portIdentifierKey = fmt.Sprintf("%s_%d", PortIdentifiers, i)
		} else {
			portIdentifierKey = fmt.Sprintf("%s_%d", RemotePortIdentifiers, i)
		}
		start := (i - 1) * MaxPortIdentifierLength
		end := i * MaxPortIdentifierLength
		if end > len(portIdentifiers) {
			end = len(portIdentifiers)
		}
		publishContext[portIdentifierKey] = portIdentifiers[start:end]
	}
	csmlog.WithContext(ctx).Debugf("Port identifiers in publish context: %s", portIdentifiers)
	if isLocal {
		publishContext[PortIdentifierKeyCount] = strconv.Itoa(keyCount)
		publishContext[PublishContextLUNAddress] = lunid
	} else {
		publishContext[RemotePortIdentifierKeyCount] = strconv.Itoa(keyCount)
		publishContext[RemotePublishContextLUNAddress] = lunid
	}
	return &csi.ControllerPublishVolumeResponse{PublishContext: publishContext}, nil
}

func getMVLockKey(symID, tgtMaskingViewID string) string {
	return symID + ":" + tgtMaskingViewID
}

// IsNodeNVMe - Takes a sym id, node id as input and based on the transport protocol setting
// and the existence of the host on array, it returns a bool to indicate if the Host
// on array is NVMe or not
func (s *service) IsNodeNVMe(ctx context.Context, symID, nodeID string, pmaxClient pmax.Pmax, adoptedID ...string) (bool, error) {
	// BFS host adoption: adopted hosts are FC-only (MVP), not NVMe
	var aid string
	if len(adoptedID) > 0 {
		aid = adoptedID[0]
	} else {
		var err error
		aid, err = s.getAdoptedHostIDFromNodeLabels(ctx, symID, nodeID)
		if err != nil {
			return false, err
		}
	}
	if aid != "" {
		csmlog.WithContext(ctx).Debugf("IsNodeNVMe: host %s is adopted on array %s, protocol is FC (not NVMe)", aid, symID)
		return false, nil
	}
	nvmeTCPHostID, _, nvmeTCPMaskingViewID := s.GetNVMETCPHostSGAndMVIDFromNodeID(nodeID)
	if s.opts.TransportProtocol == NvmeTCPTransportProtocol || s.useNVMeTCP {
		csmlog.WithContext(ctx).Debugf("Preferred transport protocol is set to NVME/TCP, checking node %s on array %s (MV: %s, Host: %s)",
			nodeID, symID, nvmeTCPMaskingViewID, nvmeTCPHostID)
		// Check if NVME MV exists
		_, nvmeMvErr := pmaxClient.GetMaskingViewByID(ctx, symID, nvmeTCPMaskingViewID)
		if nvmeMvErr == nil {
			csmlog.WithContext(ctx).Debugf("Found NVMe masking view %s for node %s on array %s", nvmeTCPMaskingViewID, nodeID, symID)
			return true, nil
		}
		// Check if NVMe Host exists
		nvmetcpHost, nvmetcpHostErr := pmaxClient.GetHostByID(ctx, symID, nvmeTCPHostID)
		if nvmetcpHostErr == nil {
			if nvmetcpHost.HostType == NVMETCPHostType {
				csmlog.WithContext(ctx).Debugf("Found NVMe host %s for node %s on array %s", nvmeTCPHostID, nodeID, symID)
				return true, nil
			}
		}
		csmlog.WithContext(ctx).Infof("Could not locate NVMe host/MV for node %s on array %s (Host: %s, MV: %s)",
			nodeID, symID, nvmeTCPHostID, nvmeTCPMaskingViewID)
		return false, fmt.Errorf("Failed to fetch host id from array %s for node: %s", symID, nodeID)
	}
	return false, nil
}

// IsNodeISCSI - Takes a sym id, node id as input and based on the transport protocol setting
// and the existence of the host on array, it returns a bool to indicate if the Host
// on array is ISCSI or not
func (s *service) IsNodeISCSI(ctx context.Context, symID, nodeID string, pmaxClient pmax.Pmax, adoptedID ...string) (bool, error) {
	// BFS host adoption: adopted hosts are FC-only (MVP), not iSCSI
	var aid string
	if len(adoptedID) > 0 {
		aid = adoptedID[0]
	} else {
		var err error
		aid, err = s.getAdoptedHostIDFromNodeLabels(ctx, symID, nodeID)
		if err != nil {
			return false, err
		}
	}
	if aid != "" {
		csmlog.WithContext(ctx).Debugf("IsNodeISCSI: host %s is adopted on array %s, protocol is FC (not iSCSI)", aid, symID)
		return false, nil
	}
	if s.opts.IsVsphereEnabled {
		err := s.getHostForVsphere(ctx, symID, pmaxClient)
		if err == nil {
			return false, nil
		}
		return false, fmt.Errorf("Failed to fetch host/host group from array for node %s err: %s", nodeID, err.Error())
	}

	fcHostID, _, fcMaskingViewID := s.GetFCHostSGAndMVIDFromNodeID(nodeID)
	iSCSIHostID, _, iSCSIMaskingViewID := s.GetISCSIHostSGAndMVIDFromNodeID(nodeID)
	if s.opts.TransportProtocol == FcTransportProtocol || s.opts.TransportProtocol == "" {
		csmlog.WithContext(ctx).Debugf("Preferred transport protocol is set to FC, checking node %s on array %s (FC MV: %s, iSCSI MV: %s)",
			nodeID, symID, fcMaskingViewID, iSCSIMaskingViewID)
		_, fcmverr := pmaxClient.GetMaskingViewByID(ctx, symID, fcMaskingViewID)
		if fcmverr == nil {
			return false, nil
		}
		// Check if ISCSI MV exists
		_, iscsimverr := pmaxClient.GetMaskingViewByID(ctx, symID, iSCSIMaskingViewID)
		if iscsimverr == nil {
			return true, nil
		}
		// Check if FC Host exists
		fcHost, fcHostErr := pmaxClient.GetHostByID(ctx, symID, fcHostID)
		if fcHostErr == nil {
			if fcHost.HostType == "Fibre" {
				return false, nil
			}
		}
		// Check if ISCSI Host exists
		iscsiHost, iscsiHostErr := pmaxClient.GetHostByID(ctx, symID, iSCSIHostID)
		if iscsiHostErr == nil {
			if iscsiHost.HostType == "iSCSI" {
				return true, nil
			}
		}

	} else if s.opts.TransportProtocol == IscsiTransportProtocol {
		csmlog.WithContext(ctx).Debugf("Preferred transport protocol is set to ISCSI, checking node %s on array %s (iSCSI MV: %s, FC MV: %s)",
			nodeID, symID, iSCSIMaskingViewID, fcMaskingViewID)
		// Check if ISCSI MV exists
		_, iscsimverr := pmaxClient.GetMaskingViewByID(ctx, symID, iSCSIMaskingViewID)
		if iscsimverr == nil {
			return true, nil
		}

		// Check if ISCSI Host exists
		iscsiHost, iscsiHostErr := pmaxClient.GetHostByID(ctx, symID, iSCSIHostID)
		if iscsiHostErr == nil {
			if iscsiHost.HostType == "iSCSI" {
				return true, nil
			}
		}
		// Check if FC Host exists
		fcHost, fcHostErr := pmaxClient.GetHostByID(ctx, symID, fcHostID)
		if fcHostErr == nil {
			if fcHost.HostType == "Fibre" {
				return false, nil
			}
		}
	}

	csmlog.WithContext(ctx).Infof("Could not locate iSCSI/FC host/MV for node %s on array %s (FC Host: %s, FC MV: %s, iSCSI Host: %s, iSCSI MV: %s)",
		nodeID, symID, fcHostID, fcMaskingViewID, iSCSIHostID, iSCSIMaskingViewID)
	return false, fmt.Errorf("Failed to fetch host id from array %s for node: %s", symID, nodeID)
}

// GetVolumeByID - Takes a CSI volume ID and checks for its existence on array
// along with matching with the volume identifier. Returns back the volume name
// on array, device ID, volume structure
func volumeIdentifiersMatch(expected, actual string) bool {
	if expected == "" || actual == expected {
		return expected != ""
	}

	suffix := "-" + expected
	if !strings.HasSuffix(actual, suffix) {
		return false
	}

	tenantPrefix := strings.TrimSuffix(actual, suffix)
	return len(tenantPrefix) <= MaxClusterPrefixLength
}

func deletionMarkedVolumeMatches(expected, actual string) bool {
	if !strings.HasPrefix(actual, DeletionPrefix) {
		return false
	}
	return volumeIdentifiersMatch(expected, strings.TrimPrefix(actual, DeletionPrefix))
}

func (s *service) GetVolumeByID(ctx context.Context,
	volID string, pmaxClient pmax.Pmax,
) (string, string, *types.Volume, error) {
	// parse the volume and get the array serial and volume ID
	volName, symID, devID, _, _, err := s.parseCsiID(volID)
	if err != nil {
		return "", "", nil, status.Errorf(codes.InvalidArgument,
			"volID: %s malformed. Error: %s", volID, err.Error())
	}

	vol, err := pmaxClient.GetVolumeByID(ctx, symID, devID)
	if err != nil {
		if strings.Contains(err.Error(), cannotBeFound) {
			return "", "", nil, status.Errorf(codes.NotFound,
				"Volume not found (Array: %s, Volume: %s)status %s",
				symID, devID, err.Error())
		}
		return "", "", nil, status.Errorf(codes.Internal,
			"failure checking volume (Array: %s, Volume: %s)status %s",
			symID, devID, err.Error())
	}
	if !volumeIdentifiersMatch(volName, vol.VolumeIdentifier) {
		return "", "", nil, status.Errorf(codes.FailedPrecondition,
			failedToValidateVolumeNameAndID)
	}
	return symID, devID, vol, nil
}

// GetMaskingViewAndSGDetails - Takes a list of SGs and returns the list of associated masking views
// and individual storage group objects. The storage group objects are returned as
// they can avoid any extra queries (since they have been already queried in this function)
func (s *service) GetMaskingViewAndSGDetails(ctx context.Context, symID string, sgIDs []string, pmaxClient pmax.Pmax) ([]string, []*types.StorageGroup, error) {
	maskingViewIDs := make([]string, 0)
	storageGroups := make([]*types.StorageGroup, 0)
	// Fetch each SG this device is part of
	for _, sgID := range sgIDs {
		sg, err := pmaxClient.GetStorageGroup(ctx, symID, sgID)
		if err != nil {
			return nil, nil, status.Error(codes.Internal, "Failed to fetch SG details")
		}
		storageGroups = append(storageGroups, sg)
		// Loop through the masking views and see if it is part of the masking view
		for _, mvID := range sg.MaskingView {
			maskingViewIDs = appendIfMissing(maskingViewIDs, mvID)
		}
	}
	return maskingViewIDs, storageGroups, nil
}

// GetHostSGAndMVIDFromNodeID - Gets the Host ID, SG ID, MV ID given a node ID and
// a boolean which indicates if node is FC or ISCSI
func (s *service) GetHostSGAndMVIDFromNodeID(nodeID string, isISCSI bool) (string, string, string) {
	if s.opts.IsVsphereEnabled {
		return s.GetVSphereFCHostSGAndMVIDFromNodeID()
	}
	if isISCSI {
		return s.GetISCSIHostSGAndMVIDFromNodeID(nodeID)
	}
	return s.GetFCHostSGAndMVIDFromNodeID(nodeID)
}

func (s *service) GetHostIDFromTemplate(nodeID string) string {
	if s.opts.NodeNameTemplate != "" {
		hostID, err := s.buildHostIDFromTemplate(nodeID)
		if err == nil {
			return hostID
		}
		csmlog.Infof("%s. Using default naming for host ", err.Error())
	}
	return CsiHostPrefix + s.getClusterPrefix() + "-" + nodeID
}

// getAdoptedHostIDFromNodeLabels resolves the BFS host adopted for symID on nodeID.
//
// The node driver publishes the adopted host through its NodeGetInfo topology
// segment, which kubelet copies onto the Node object as a label. The controller has
// no local adoption state, so it reads that label back here.
//
// Host adoption only applies when X_CSI_POWERMAX_HOST_MGMT_MODE is set to "adopt".
// In "create" mode (the default), this is a no-op: no local-state check, no
// Kubernetes API call, so every caller behaves exactly as it did before BFS host
// adoption was introduced. Gating here — rather than in each caller — guarantees
// that create-mode behavior can never drift as new call sites are added.
//
// It returns ("", nil) when host adoption is disabled, or when the node has no
// adopted host on this array. It returns ("", err) when adoption is enabled and
// the lookup itself failed. Callers must not treat such a lookup failure as "not
// adopted": for a BFS node that would silently derive a CSI-convention host name
// that does not exist on the array.
func (s *service) getAdoptedHostIDFromNodeLabels(ctx context.Context, symID, nodeID string) (string, error) {
	if s.opts.HostManagementMode != HostMgmtModeAdopt {
		return "", nil
	}
	// First check local state (only populated when running in unified node+controller mode)
	if adoptedID := s.getAdoptedHostID(symID); adoptedID != "" {
		return adoptedID, nil
	}
	if s.k8sUtils == nil {
		return "", nil
	}

	labels, err := s.k8sUtils.GetNodeLabels(nodeID)
	if err != nil {
		csmlog.WithContext(ctx).Warnf("Could not read node labels for node %s while resolving the adopted host on array %s: %s",
			nodeID, symID, err.Error())
		return "", fmt.Errorf("failed to resolve adopted host for node %s on array %s: %w", nodeID, symID, err)
	}

	hostID := labels[s.getDriverName()+"/"+symID+".adoptedHost"]
	if hostID != "" {
		csmlog.WithContext(ctx).Debugf("Found adopted host %s from node labels for array %s", hostID, symID)
	}
	return hostID, nil
}

// adoptedHostIDOrEmpty resolves the adopted host and treats a lookup failure as
// "not adopted". Only for callers that cannot surface an error and whose fallback
// behaviour is harmless for a BFS node.
func (s *service) adoptedHostIDOrEmpty(ctx context.Context, symID, nodeID string) string {
	hostID, err := s.getAdoptedHostIDFromNodeLabels(ctx, symID, nodeID)
	if err != nil {
		return ""
	}
	return hostID
}

func (s *service) buildHostIDFromTemplate(nodeID string) (
	hostID string, err error,
) {
	// get the Device ID and Array ID
	tmpltComponents := strings.Split(s.opts.NodeNameTemplate, "%")
	// Protect against mal-formed component
	numOfComponents := len(tmpltComponents)

	if numOfComponents < 3 {
		// Not well formed
		err = fmt.Errorf("The node name template %s is not formed correctly", s.opts.NodeNameTemplate)
		return "", err
	}

	nodePrefix := tmpltComponents[0]
	nodeSuffix := tmpltComponents[2]
	hostID = nodePrefix + nodeID + nodeSuffix

	// Check if the hostname has any invalid characters
	if !isValidHostID(hostID) {
		err = fmt.Errorf("Character in hostID (%s) is not acceptable", hostID)
		return "", err
	}

	return hostID, nil
}

func (s *service) GetVSphereFCHostSGAndMVIDFromNodeID() (string, string, string) {
	storageGroupID := CsiNoSrpSGPrefix + s.getClusterPrefix() + "-" + Vsphere
	maskingViewID := CsiMVPrefix + s.getClusterPrefix() + "-" + Vsphere
	return s.opts.VSphereHostName, storageGroupID, maskingViewID
}

// GetISCSIHostSGAndMVIDFromNodeID - Forms HostID, StorageGroupID, MaskingViewID
// using the NodeID and returns them
func (s *service) GetISCSIHostSGAndMVIDFromNodeID(nodeID string) (string, string, string) {
	sanitizedNodeID := strings.ReplaceAll(nodeID, ".", "-")
	hostID := s.GetHostIDFromTemplate(sanitizedNodeID)
	storageGroupID := CsiNoSrpSGPrefix + s.getClusterPrefix() + "-" + sanitizedNodeID
	maskingViewID := CsiMVPrefix + s.getClusterPrefix() + "-" + sanitizedNodeID
	return hostID, storageGroupID, maskingViewID
}

// GetFCHostSGAndMVIDFromNodeID - Forms fibrechannel HostID, StorageGroupID, MaskingViewID
// These are the same as iSCSI except for "_FC" is added as a suffix.
func (s *service) GetFCHostSGAndMVIDFromNodeID(nodeID string) (string, string, string) {
	hostID, storageGroupID, maskingViewID := s.GetISCSIHostSGAndMVIDFromNodeID(nodeID)
	return hostID + FCSuffix, storageGroupID + FCSuffix, maskingViewID + FCSuffix
}

// GetNVMETCPHostSGAndMVIDFromNodeID - Forms fibrechannel HostID, StorageGroupID, MaskingViewID
// These are the same as iSCSI except for "_FC" is added as a suffix.
func (s *service) GetNVMETCPHostSGAndMVIDFromNodeID(nodeID string) (string, string, string) {
	hostID, storageGroupID, maskingViewID := s.GetISCSIHostSGAndMVIDFromNodeID(nodeID)
	return hostID + NVMETCPSuffix, storageGroupID + NVMETCPSuffix, maskingViewID + NVMETCPSuffix
}

func (s *service) ControllerUnpublishVolume(
	ctx context.Context,
	req *csi.ControllerUnpublishVolumeRequest) (
	*csi.ControllerUnpublishVolumeResponse, error,
) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "ControllerUnpublishVolume",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("ControllerUnpublishVolume called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}

	volID := req.GetVolumeId()
	if volID == "" {
		csmlog.WithContext(ctx).Error("GetVolumeId : Volume ID is required ")
		return nil, status.Error(codes.InvalidArgument,
			"Volume ID is required")
	}
	_, symID, devID, remoteSymID, remoteVolID, err := s.parseCsiID(volID)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("Invalid volumeid: %s", volID)
		return nil, status.Errorf(codes.InvalidArgument, "Invalid volume id: %s", volID)
	}

	pmaxClient, err := s.GetPowerMaxClient(symID, remoteSymID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}
	volumeID := volumeIDType(volID)
	if err := volumeID.checkAndUpdatePendingState(&controllerPendingState); err != nil {
		return nil, err
	}
	defer volumeID.clearPending(&controllerPendingState)

	nodeID := req.GetNodeId()
	if nodeID == "" {
		csmlog.WithContext(ctx).Error("Node ID is required")
		return nil, status.Error(codes.InvalidArgument,
			"Node ID is required")
	}

	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		csmlog.WithContext(ctx).Error("Failed to probe with error: " + err.Error())
		return nil, err
	}

	// Metro site-failure handling: proactively detect the winning array.
	// ControllerUnpublishVolume has no VolumeContext; look up the volume's
	// RDF group from the array to pass the correct group to CheckMetroState.
	if remoteSymID != "" && s.isMetroSiteFailureHandlingEnabled() {
		localRDFGroupNo := ""
		remoteRDFGroupNo := ""
		if vol, volErr := pmaxClient.GetVolumeByID(ctx, symID, devID); volErr == nil && len(vol.RDFGroupIDList) > 0 {
			localRDFGroupNo = strconv.Itoa(vol.RDFGroupIDList[0].RDFGroupNumber)
			if pair, pairErr := pmaxClient.GetRDFDevicePairInfo(ctx, symID, localRDFGroupNo, devID); pairErr == nil {
				remoteRDFGroupNo = strconv.Itoa(pair.RemoteRdfGroupNumber)
			}
		}
		if err := s.logMetroStateCheck(ctx, "ControllerUnpublishVolume", symID, remoteSymID, localRDFGroupNo, remoteRDFGroupNo); err != nil {
			return nil, err
		}
	}

	// Check if devID is a file system
	_, err = pmaxClient.GetVolumeByID(ctx, symID, devID)
	if err != nil {
		csmlog.WithContext(ctx).Debugf("Error:(%s) fetching volume with ID %s", err.Error(), devID)
		csmlog.WithContext(ctx).Debugf("continuing with fileSystem...")
		// found file system
		return file.DeleteNFSExport(ctx, reqID, symID, devID, pmaxClient)
	}

	// Fetch the volume details from array
	symID, devID, vol, err := s.GetVolumeByID(ctx, volID, pmaxClient)
	if err != nil {
		// CSI sanity test will call this idempotently and expects pass
		if strings.Contains(err.Error(), notFound) || strings.Contains(err.Error(), failedToValidateVolumeNameAndID) {
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}
		csmlog.WithContext(ctx).Error("GetVolumeByID Error: " + err.Error())
		return nil, err
	}
	// Non-uniform Metro: check if node has a host on the local array before
	// attempting local unpublish. If not, skip it — the volume was never
	// published on this array for this node.
	if remoteSymID != "" && !s.nodeHasHostOnArray(ctx, pmaxClient, symID, nodeID) {
		csmlog.Infof("Skipping local array %s unpublish for node %s: node has no host on local array (non-uniform Metro)", symID, nodeID)
	} else {
		err = s.unpublishVolume(ctx, reqID, vol, nodeID, symID, symID, devID)
		if err != nil {
			return nil, err
		}
	}

	// Fetch the volume details from secondary array
	if remoteSymID != "" {
		// Non-uniform Metro: check if node has a host on the remote array.
		// If not, skip remote unpublish — the volume was never published there.
		if !s.nodeHasHostOnArray(ctx, pmaxClient, remoteSymID, nodeID) {
			csmlog.Infof("Skipping remote array %s unpublish for node %s: node has no host on remote array (non-uniform Metro)", remoteSymID, nodeID)
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}
		csmlog.Debugf("Attempting unpublish of remote Metro volume %s on array %s for node %s", remoteVolID, remoteSymID, nodeID)
		remVol, err := pmaxClient.GetVolumeByID(ctx, remoteSymID, remoteVolID)
		if err != nil {
			// CSI sanity test will call this idempotently and expects pass
			if strings.Contains(err.Error(), notFound) || strings.Contains(err.Error(), failedToValidateVolumeNameAndID) {
				return &csi.ControllerUnpublishVolumeResponse{}, nil
			}
			csmlog.WithContext(ctx).Error("GetVolumeByID Error: " + err.Error())
			return nil, err
		}
		err = s.unpublishVolume(ctx, reqID, remVol, nodeID, remoteSymID, remoteSymID, remVol.VolumeID)
		if err != nil {
			return nil, err
		}
	}
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

func (s *service) unpublishVolume(ctx context.Context, reqID string, vol *types.Volume, nodeID, clientSymID, symID, devID string) error {
	// log all parameters used in ControllerUnpublishVolume call
	fields := map[string]interface{}{
		"SymmetrixID":  symID,
		"VolumeId":     vol.VolumeID,
		"NodeId":       nodeID,
		"CSIRequestID": reqID,
	}
	csmlog.WithFields(fields).Info("Executing ControllerUnpublishVolume with following fields")

	// Determine if the volume is in a FC or ISCSI MV
	_, tgtFCStorageGroupID, tgtFCMaskingViewID := s.GetFCHostSGAndMVIDFromNodeID(nodeID)
	_, tgtISCSIStorageGroupID, tgtISCSIMaskingViewID := s.GetISCSIHostSGAndMVIDFromNodeID(nodeID)
	_, tgtNVMeTCPStorageGroupID, tgtNVMeTCPMaskingViewID := s.GetNVMETCPHostSGAndMVIDFromNodeID(nodeID)
	isISCSI := false
	isNVMeTCP := false

	if s.opts.IsVsphereEnabled {
		_, tgtFCStorageGroupID, tgtFCMaskingViewID = s.GetVSphereFCHostSGAndMVIDFromNodeID()
	}

	// Check if volume is part of the Storage group
	currentSGIDs := vol.StorageGroupIDList
	volumeInStorageGroup := false
	for _, storageGroupID := range currentSGIDs {
		if storageGroupID == tgtFCStorageGroupID {
			volumeInStorageGroup = true
			break
		} else if storageGroupID == tgtISCSIStorageGroupID {
			volumeInStorageGroup = true
			isISCSI = true
			break
		} else if storageGroupID == tgtNVMeTCPStorageGroupID {
			volumeInStorageGroup = true
			isNVMeTCP = true
			break
		}
	}

	if !volumeInStorageGroup {
		csmlog.WithContext(ctx).Debug("volume already unpublished")
		return nil
	}
	var tgtStorageGroupID, tgtMaskingViewID string
	if isISCSI {
		tgtStorageGroupID = tgtISCSIStorageGroupID
		tgtMaskingViewID = tgtISCSIMaskingViewID
	} else if isNVMeTCP {
		tgtStorageGroupID = tgtNVMeTCPStorageGroupID
		tgtMaskingViewID = tgtNVMeTCPMaskingViewID
	} else {
		tgtStorageGroupID = tgtFCStorageGroupID
		tgtMaskingViewID = tgtFCMaskingViewID
	}
	waitChan, lockChan, err := s.sgSvc.requestRemoveVolumeFromSGMV(ctx, tgtStorageGroupID, tgtMaskingViewID, reqID, clientSymID, symID, devID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return err
	}
	csmlog.WithContext(ctx).Infof("reqID %s devID %s waitChan %v lockChan %v", reqID, devID, waitChan, lockChan)
	for done := false; !done; {
		select {
		case response := <-waitChan:
			err = response.err
			if err != nil {
				csmlog.WithContext(ctx).Infof("Received error %s on waitChan %v reqID %s", err, waitChan, reqID)
			}
			close(waitChan)
			done = true
		case <-lockChan:
			// We own the lock, and should process the service
			s.sgSvc.runRemoveVolumesFromSGMV(ctx, symID, tgtStorageGroupID)
		}
	}
	return err
}

func (s *service) ValidateVolumeCapabilities(
	ctx context.Context,
	req *csi.ValidateVolumeCapabilitiesRequest) (
	*csi.ValidateVolumeCapabilitiesResponse, error,
) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "ValidateVolumeCapabilities",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("ValidateVolumeCapabilities called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}

	volID := req.GetVolumeId()
	// parse the volume and get the array serial and volume ID
	volName, symID, devID, _, _, err := s.parseCsiID(volID)
	if err != nil {
		csmlog.WithContext(ctx).Error(fmt.Sprintf("volID: %s malformed. Error: %s", volID, err.Error()))
		return nil, status.Errorf(codes.InvalidArgument,
			"volID: %s malformed. Error: %s", volID, err.Error())
	}
	pmaxClient, err := s.GetPowerMaxClient(symID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}

	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		csmlog.WithContext(ctx).Error("Failed to probe with error: " + err.Error())
		return nil, err
	}

	// log all parameters used in ValidateVolumeCapabilities call
	fields := map[string]interface{}{
		"SymmetrixID":  symID,
		"VolumeId":     volID,
		"CSIRequestID": reqID,
	}
	csmlog.WithFields(fields).Info("Executing ValidateVolumeCapabilities with following fields")

	vol, err := pmaxClient.GetVolumeByID(ctx, symID, devID)
	if err != nil {
		csmlog.WithContext(ctx).Error(fmt.Sprintf("failure checking volume (Array: %s, Volume: %s)status for capabilities: %s",
			symID, devID, err.Error()))
		return nil, status.Errorf(codes.NotFound,
			"failure checking volume (Array: %s, Volume: %s)status for capabilities: %s",
			symID, devID, err.Error())
	}

	if !volumeIdentifiersMatch(volName, vol.VolumeIdentifier) {
		csmlog.WithContext(ctx).Error("Failed to validate combination of Volume Name and Volume ID")
		return nil, status.Errorf(codes.NotFound,
			"Failed to validate combination of Volume Name and Volume ID")
	}

	attributes := req.GetVolumeContext()
	validContext, reasonContext := s.valVolumeContext(ctx, attributes, vol, symID, pmaxClient)
	if validContext != true {
		csmlog.WithContext(ctx).Error(fmt.Sprintf("Failure checking volume context (Array: %s, Volume: %s): %s",
			symID, devID, reasonContext))
		return nil, status.Errorf(codes.Internal,
			"Failure checking volume context (Array: %s, Volume: %s): %s",
			symID, devID, reasonContext)
	}

	vcs := req.GetVolumeCapabilities()
	supported, reason := valVolumeCaps(vcs, vol)

	resp := &csi.ValidateVolumeCapabilitiesResponse{}
	if supported {
		// The optional fields volume_context and parameters are not passed.
		confirmed := &csi.ValidateVolumeCapabilitiesResponse_Confirmed{}
		confirmed.VolumeCapabilities = vcs
		confirmed.VolumeContext = attributes
		resp.Confirmed = confirmed
	} else {
		resp.Message = reason
	}

	return resp, nil
}

func accTypeIsBlock(vcs []*csi.VolumeCapability) bool {
	for _, vc := range vcs {
		if at := vc.GetBlock(); at != nil {
			return true
		}
	}
	return false
}

func accTypeIsNFS(vcs []*csi.VolumeCapability) bool {
	for _, vc := range vcs {
		if vc.GetMount().GetFsType() == NFS {
			return true
		}
	}
	return false
}

func checkValidAccessTypes(vcs []*csi.VolumeCapability) bool {
	for _, vc := range vcs {
		if vc == nil {
			continue
		}
		atblock := vc.GetBlock()
		if atblock != nil {
			continue
		}
		atmount := vc.GetMount()
		if atmount != nil {
			continue
		}
		// Unknown access type, we should reject it.
		return false
	}
	return true
}

func (s *service) valVolumeContext(ctx context.Context, attributes map[string]string, vol *types.Volume, symID string, pmaxClient pmax.Pmax) (bool, string) {
	foundSP := false
	foundSL := false
	sp := attributes[StoragePoolParam]
	sl := attributes[ServiceLevelParam]

	// set the right initial values
	if sl == "" {
		foundSL = true
	}
	if sp == "" {
		foundSP = true
	}
	// for each storage group the volume is in, check if the service level and/or pool match
	if len(vol.StorageGroupIDList) == 0 {
		return false, "Unable to find any associated Storage Groups"
	}
	for _, sgID := range vol.StorageGroupIDList {
		sg, err := pmaxClient.GetStorageGroup(ctx, symID, sgID)
		if err == nil {
			if (sl != "") && (sl == sg.SLO) {
				foundSL = true
			}
			if (sp != "") && (sp == sg.SRP) {
				foundSP = true
			}
		}
		if foundSP == true && foundSL == true {
			return true, ""
		}
	}
	msg := fmt.Sprintf("Unable to validate context (SRP=%v, SLO=%v)", foundSP, foundSL)
	return false, msg
}

func valVolumeCaps(
	vcs []*csi.VolumeCapability, _ *types.Volume,
) (bool, string) {
	var (
		supported = true
		isBlock   = accTypeIsBlock(vcs)
		reason    string
	)
	// Check that all access types are valid
	if !checkValidAccessTypes(vcs) {
		return false, errUnknownAccessType
	}

	for _, vc := range vcs {
		am := vc.GetAccessMode()
		if am == nil {
			continue
		}
		switch am.Mode {
		case csi.VolumeCapability_AccessMode_UNKNOWN:
			supported = false
			reason = errUnknownAccessMode
			break
		case csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER:
			break
		case csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER:
			break
		case csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER:
			break
		case csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY:
			break
		case csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY:
			break
		case csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER:
			fallthrough
		case csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER:
			if !isBlock {
				supported = false
				reason = errNoMultiNodeWriter
			}
			break
		default:
			// This is to guard against new access modes not understood
			supported = false
			reason = errUnknownAccessMode
		}
	}

	return supported, reason
}

func (s *service) ListVolumes(
	_ context.Context,
	_ *csi.ListVolumesRequest) (
	*csi.ListVolumesResponse, error,
) {
	return nil, status.Error(codes.Unimplemented, "")
}

func (s *service) ListSnapshots(
	_ context.Context,
	_ *csi.ListSnapshotsRequest) (
	*csi.ListSnapshotsResponse, error,
) {
	return nil, status.Error(codes.Unimplemented, "")
}

func (s *service) GetCapacity(
	ctx context.Context,
	req *csi.GetCapacityRequest) (
	*csi.GetCapacityResponse, error,
) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "GetCapacity",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("GetCapacity called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}

	params := req.GetParameters()
	symmetrixID := params[SymmetrixIDParam]
	if symmetrixID == "" {
		accessibilityTopology := req.GetAccessibleTopology()
		var topoErr error
		symmetrixID, topoErr = s.selectArrayFromTopology(accessibilityTopology)
		if topoErr != nil {
			csmlog.WithContext(ctx).Error(topoErr.Error())
			return nil, topoErr
		}
	}

	pmaxClient, err := s.GetPowerMaxClient(symmetrixID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}

	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		csmlog.WithContext(ctx).Error("Failed to probe with error: " + err.Error())
		return nil, err
	}

	// Storage (resource) Pool. Validate it against exist Pools
	storagePoolID := s.resolveParameter(params, symmetrixID, StoragePoolParam, "")
	err = s.validateStoragePoolID(ctx, symmetrixID, storagePoolID, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Errorf(codes.InvalidArgument, "%s", err.Error())
	}

	// log all parameters used in GetCapacity call
	fields := map[string]interface{}{
		"SymmetrixID":  symmetrixID,
		"SRP":          storagePoolID,
		"CSIRequestID": reqID,
	}
	csmlog.WithFields(fields).Info("Executing ValidateVolumeCapabilities with following fields")

	// Get storage pool capacities
	srpCap, fba, ckd, err := s.getStoragePoolCapacities(ctx, symmetrixID, storagePoolID, pmaxClient)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Could not retrieve StoragePool %s. Error(%s)", storagePoolID, err.Error())
	}
	var totalSrpCapInGB float64
	var usedSrpCapInGB float64
	if srpCap != nil {
		totalSrpCapInGB = srpCap.UsableTotInTB * 1024
		usedSrpCapInGB = srpCap.UsableUsedInTB * 1024
	} else if (fba != nil) || (ckd != nil) {
		var totalCkdCapInGB float64
		var usedCkdCapInGB float64
		var totalFbaCapInGB float64
		var usedFbaCapInGB float64
		if ckd != nil {
			totalCkdCapInGB = ckd.Provisioned.UsableTotInTB * 1024.0
			usedCkdCapInGB = ckd.Provisioned.UsableUsedInTB * 1024.0
		}

		if fba != nil {
			totalFbaCapInGB = fba.Provisioned.UsableTotInTB * 1024.0
			usedFbaCapInGB = fba.Provisioned.UsableUsedInTB * 1024.0
		}
		totalSrpCapInGB = totalFbaCapInGB + totalCkdCapInGB
		usedSrpCapInGB = usedFbaCapInGB + usedCkdCapInGB
	}
	remainingCapInGB := totalSrpCapInGB - usedSrpCapInGB
	remainingCapInBytes := remainingCapInGB * 1024 * 1024 * 1024

	return &csi.GetCapacityResponse{
		AvailableCapacity: int64(remainingCapInBytes),
		MaximumVolumeSize: wrapperspb.Int64(MaxVolumeSizeBytes),
	}, nil
}

// Return the storage pool capacities of types.SrpCap
func (s *service) getStoragePoolCapacities(ctx context.Context, symmetrixID, storagePoolID string, pmaxClient pmax.Pmax) (*types.SrpCap, *types.FbaCap, *types.CkdCap, error) {
	// Get storage pool info
	srp, err := pmaxClient.GetStoragePool(ctx, symmetrixID, storagePoolID)
	if err != nil {
		return nil, nil, nil, status.Errorf(codes.Internal, "Could not retrieve StoragePool %s. Error(%s)", storagePoolID, err.Error())
	}
	if srp.SrpCap != nil {
		csmlog.WithContext(ctx).Infof("StoragePoolCapacities: %#v", srp.SrpCap)
		return srp.SrpCap, nil, nil, nil
	}
	if (srp.FbaCap != nil) || (srp.CkdCap != nil) {
		csmlog.WithContext(ctx).Infof("StoragePoolCapacities(Fba/Ckd) : %#v StoragePoolCapacities(Fba/Ckd) : %#v ", srp.FbaCap, srp.CkdCap)
		return nil, srp.FbaCap, srp.CkdCap, nil
	}
	return nil, nil, nil, status.Errorf(codes.Internal, "all capacities for StoragePool '%s' are empty", storagePoolID)
}

func (s *service) ControllerGetCapabilities(
	ctx context.Context,
	_ *csi.ControllerGetCapabilitiesRequest) (
	*csi.ControllerGetCapabilitiesResponse, error,
) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "ControllerGetCapabilities",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("ControllerGetCapabilities called")

	capabilities := []*csi.ControllerServiceCapability{
		{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
				},
			},
		},
		{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
				},
			},
		},
		{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: csi.ControllerServiceCapability_RPC_GET_CAPACITY,
				},
			},
		},
		{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
				},
			},
		},
		{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: csi.ControllerServiceCapability_RPC_CLONE_VOLUME,
				},
			},
		},
		{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
				},
			},
		},
		{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: csi.ControllerServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER,
				},
			},
		},
	}

	healthMonitorCapabilities := []*csi.ControllerServiceCapability{
		{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: csi.ControllerServiceCapability_RPC_VOLUME_CONDITION,
				},
			},
		},
		{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: csi.ControllerServiceCapability_RPC_GET_VOLUME,
				},
			},
		},
	}

	if s.opts.IsHealthMonitorEnabled {
		capabilities = append(capabilities, healthMonitorCapabilities...)
	}

	return &csi.ControllerGetCapabilitiesResponse{
		Capabilities: capabilities,
	}, nil
}

// ControllerModifyVolume is not implemented for PowerMax.
// PowerMax does not have suitable volume parameters that can be modified
// through the CSI ControllerModifyVolume RPC. The MODIFY_VOLUME capability
// is intentionally not advertised by this driver.
func (s *service) ControllerModifyVolume(
	ctx context.Context,
	_ *csi.ControllerModifyVolumeRequest) (
	*csi.ControllerModifyVolumeResponse, error,
) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "ControllerModifyVolume",
	}).Info("ControllerModifyVolume called but not implemented for PowerMax")

	return nil, status.Error(codes.Unimplemented,
		"ControllerModifyVolume is not supported for PowerMax: "+
			"there are no suitable volume parameters to be modified through this RPC")
}

func (s *service) controllerProbe(ctx context.Context) error {
	defer csmlog.WithContext(ctx).Debug("Exiting controllerProbe")
	// Check that we have the details needed to login to the Gateway
	if !s.opts.UseProxy && s.opts.Endpoint == "" {
		return status.Error(codes.FailedPrecondition,
			"missing Unisphere endpoint")
	}
	if s.opts.User == "" {
		return status.Error(codes.FailedPrecondition,
			"missing Unisphere user")
	}

	if s.opts.Password == "" {
		return status.Error(codes.FailedPrecondition,
			"missing Unisphere password")
	}

	csmlog.WithContext(ctx).Debugf("Portgroups length is: %d", len(s.opts.PortGroups))
	for _, p := range s.opts.PortGroups {
		csmlog.WithContext(ctx).Debugf("Portgroups include: %s", p)
	}

	err := s.createPowerMaxClients(ctx)
	if err != nil {
		return err
	}
	return nil
}

func (s *service) requireProbe(ctx context.Context, pmaxClient pmax.Pmax) error {
	// If we're using the proxy, the throttling is in the proxy in front of U4V.
	// so we can handle a large number of pending requests.
	// Otherwise, a small number since there's no protection for U4V.
	if s.opts.UseProxy {
		controllerPendingState.maxPending = 50
		snapshotPendingState.maxPending = 50
	} else {
		controllerPendingState.maxPending = s.opts.GrpcMaxThreads
		snapshotPendingState.maxPending = s.opts.GrpcMaxThreads
	}
	if pmaxClient == nil {
		if !s.opts.AutoProbe {
			return status.Error(codes.FailedPrecondition,
				"Controller Service has not been probed")
		}
		csmlog.WithContext(ctx).Debug("probing controller service automatically")
		if err := s.controllerProbe(ctx); err != nil {
			return status.Errorf(codes.FailedPrecondition,
				"failed to probe/init plugin: %s", err.Error())
		}
	}
	return nil
}

// SelectPortGroup - Selects a Port Group randomly from the list of supplied port groups
func (s *service) SelectPortGroup() (string, error) {
	if len(s.opts.PortGroups) == 0 {
		return "", fmt.Errorf("No port groups have been supplied")
	}

	// select a random port group
	n := rand.Int() % len(s.opts.PortGroups) // #nosec G404
	pg := s.opts.PortGroups[n]
	return pg, nil
}

// SelectOrCreatePortGroup - Selects or Creates a PG given a symId and host
// and the host type
func (s *service) SelectOrCreatePortGroup(ctx context.Context, symID string, host *types.Host, pmaxClient pmax.Pmax) (string, error) {
	if host == nil {
		return "", fmt.Errorf("SelectOrCreatePortGroup: host can't be nil")
	}
	if s.opts.IsVsphereEnabled {
		return s.opts.VSpherePortGroup, nil
	}
	if host.HostType == "Fibre" {
		return s.SelectOrCreateFCPGForHost(ctx, symID, host, pmaxClient)
	}
	return s.SelectPortGroup()
}

// getUsableFCPortsForHost returns the SCSI_FC director ports that the host's
// initiators are logged in on. These are the ports eligible for a CSI FC port group.
// An empty result means no CSI volume can be masked to this host over FC.
func (s *service) getUsableFCPortsForHost(ctx context.Context, symID string, host *types.Host, pmaxClient pmax.Pmax) ([]string, error) {
	var portListFromHost []string
	if host == nil || host.HostType != "Fibre" {
		return portListFromHost, nil
	}
	scsiPortList, err := pmaxClient.GetPortListByProtocol(ctx, symID, "SCSI_FC")
	if err != nil {
		return nil, fmt.Errorf("failed to fetch SCSI_FC ports for array %s: %w", symID, err)
	}
	var scsiPorts []string
	for _, portKey := range scsiPortList.SymmetrixPortKey {
		scsiPorts = append(scsiPorts, fmt.Sprintf("%s:%s", portKey.DirectorID, portKey.PortID))
	}
	for _, initiator := range host.Initiators {
		initList, err := pmaxClient.GetInitiatorList(ctx, symID, initiator, false, false)
		if err != nil {
			csmlog.WithContext(ctx).Errorf("Failed to get details for initiator - %s", initiator)
			continue
		}
		for _, initiatorID := range initList.InitiatorIDs {
			_, dirPort, _, err := splitFibreChannelInitiatorID(initiatorID)
			// Filter SCSI_FC ports; skip the port if it is not a SCSI_FC port
			if err != nil || !slices.Contains(scsiPorts, dirPort) {
				continue
			}
			// Verify the initiator is on fabric and logged in before using its port
			initiatorDetails, err := pmaxClient.GetInitiatorByID(ctx, symID, initiatorID)
			if err != nil {
				csmlog.WithContext(ctx).Errorf("Failed to get details for initiator %s - %s", initiatorID, err.Error())
				continue
			}
			if initiatorDetails == nil {
				csmlog.WithContext(ctx).Warnf("No details returned for initiator %s, skipping", initiatorID)
				continue
			}
			if !initiatorDetails.OnFabric || !initiatorDetails.LoggedIn {
				csmlog.WithContext(ctx).Debugf("Skipping initiator %s for port group - OnFabric: %t, LoggedIn: %t", initiatorID, initiatorDetails.OnFabric, initiatorDetails.LoggedIn)
				continue
			}
			portListFromHost = appendIfMissing(portListFromHost, dirPort)
		}
	}
	return portListFromHost, nil
}

// SelectOrCreateFCPGForHost - Selects or creates a Fibre Channel PG given a symid and host
func (s *service) SelectOrCreateFCPGForHost(ctx context.Context, symID string, host *types.Host, pmaxClient pmax.Pmax) (string, error) {
	if host == nil {
		return "", fmt.Errorf("SelectOrCreateFCPGForHost: host can't be nil")
	}
	validPortGroupID := ""
	hostID := host.HostID
	portListFromHost, err := s.getUsableFCPortsForHost(ctx, symID, host, pmaxClient)
	if err != nil {
		return "", err
	}
	// Sort and cap the port list at the max allowed director ports per FC port group
	sort.Strings(portListFromHost)
	if len(portListFromHost) > MaxFCPortsInPortGroup {
		csmlog.WithContext(ctx).Warnf("Limiting port group to %d ports; found %d valid ports", MaxFCPortsInPortGroup, len(portListFromHost))
		portListFromHost = portListFromHost[:MaxFCPortsInPortGroup]
	}
	if len(portListFromHost) == 0 {
		return "", fmt.Errorf("failed to find a valid initiator for hostID %s from %s", hostID, symID)
	}

	versionDetails, err := s.getVersionCache().getOrFetchVersionDetails(ctx, symID, pmaxClient)
	if err != nil {
		return "", fmt.Errorf("error in getversion API: %s", symID)
	}

	var version int

	if versionDetails.APIVersion != "" {
		version, err = strconv.Atoi(versionDetails.APIVersion)
		if err != nil {
			return "", fmt.Errorf("error in parsing Version: %s", err.Error())
		}
	}

	isV4 := s.isV4OrAbove(ctx, symID, pmaxClient)
	if version >= APIVersion103 && isV4 {
		csmlog.WithContext(ctx).Debug("API version is greater than or equal to 103. Using enhanced API")
		portGroupList, err := pmaxClient.GetPortGroupListByType(ctx, symID, "fibre")
		if err != nil {
			return "", fmt.Errorf("failed to fetch Fibre channel port groups for array(enhanced API): %s", symID)
		}

		// Guard rail: Check for null or empty Results
		if portGroupList == nil || portGroupList.Results == nil {
			csmlog.WithContext(ctx).Warn("No port groups returned from API, will attempt to create one")
		} else {
			pgPrefix := "csi-" + s.opts.ClusterPrefix
			for _, portGroup := range portGroupList.Results {
				// Filter to only CSI-managed port groups
				if !strings.Contains(portGroup.ID, pgPrefix) {
					continue
				}

				// Guard rail: Check for empty Ports array
				if portGroup.Ports == nil || len(portGroup.Ports) == 0 {
					csmlog.WithContext(ctx).Debugf("Port group %s has no ports, skipping", portGroup.ID)
					continue
				}

				var portList []string
				if portGroup.Protocol == FcIscsiID {
					csmlog.WithContext(ctx).Debugf("PortGroup: %s, Protocol: %s", portGroup.ID, portGroup.Protocol)
					for _, port := range portGroup.Ports {
						// Guard rail: Check for empty Director.ID
						if port.Director.ID == "" {
							csmlog.WithContext(ctx).Warnf("Port %s in group %s has empty Director ID, skipping", port.PortID, portGroup.ID)
							continue
						}

						csmlog.WithContext(ctx).Debugf("Port: %s, Type: %s, Director ID: %s", port.PortID, port.Type, port.Director.ID)

						// Guard rail: Make base64 decode errors non-fatal
						decodedPortID, err := base64.RawStdEncoding.DecodeString(port.PortID)
						if err != nil {
							csmlog.WithContext(ctx).Warnf("Failed to decode port ID %s in group %s: %v, skipping port", port.PortID, portGroup.ID, err)
							continue
						}
						csmlog.WithContext(ctx).Infof("Decoded port ID: %s", decodedPortID)
						out := strings.Split(string(decodedPortID), "|") // we will get in the format id|number, but we need it in id:number so split and take here
						if len(out) >= 2 {
							dirPort := fmt.Sprintf("%s:%s", port.Director.ID, out[1])
							portList = append(portList, dirPort)
						} else {
							csmlog.WithContext(ctx).Warnf("Malformed decoded port ID %s in group %s, expected format 'id|number'", string(decodedPortID), portGroup.ID)
						}
					}
				}

				// Only compare if we successfully extracted valid ports
				if len(portList) > 0 {
					sort.Strings(portList)
					sort.Strings(portListFromHost)

					if stringSlicesEqual(portList, portListFromHost) {
						validPortGroupID = portGroup.ID
						csmlog.WithContext(ctx).Debug(fmt.Sprintf("Found valid port group %s on the array %s", portGroup.ID, symID))
						break
					}
				}
			}
		}
	} else {
		fcPortGroupList, err := pmaxClient.GetPortGroupList(ctx, symID, "fibre")
		if err != nil {
			return "", fmt.Errorf("Failed to fetch Fibre channel port groups for array: %s", symID)
		}
		csmlog.WithContext(ctx).Debugf("List of Fibre Channel Port Groups fetched from array: %v", fcPortGroupList)
		filteredPGList := make([]string, 0)
		for _, portGroupID := range fcPortGroupList.PortGroupIDs {
			pgPrefix := "csi-" + s.opts.ClusterPrefix
			if strings.Contains(portGroupID, pgPrefix) {
				filteredPGList = append(filteredPGList, portGroupID)
			}
		}
		for _, portGroupID := range filteredPGList {
			portGroup, err := pmaxClient.GetPortGroupByID(ctx, symID, portGroupID)
			if err != nil {
				csmlog.WithContext(ctx).Error("Failed to fetch port group details")
				continue
			}
			var portList []string
			if (portGroup.PortGroupType == "Fibre") || (portGroup.PortGroupType == "SCSI_FC") {
				for _, portKey := range portGroup.SymmetrixPortKey {
					dirPort := fmt.Sprintf("%s:%s", portKey.DirectorID, portKey.PortID)
					portList = append(portList, dirPort)
				}
				sort.Strings(portList)
				sort.Strings(portListFromHost)

				if stringSlicesEqual(portList, portListFromHost) {
					validPortGroupID = portGroupID
					csmlog.WithContext(ctx).Debug(fmt.Sprintf("Found valid port group %s on the array %s",
						portGroupID, symID))
					break
				}
			}
		}
	}

	if validPortGroupID == "" {
		csmlog.WithContext(ctx).Warn("No port group found on the array. Attempting to create one")
		// Create a PG
		dirNames := ""
		portKeys := make([]types.PortKey, 0)
		for _, dirPortKey := range portListFromHost {
			dirPortDetails := strings.Split(dirPortKey, ":")
			portKey := types.PortKey{
				DirectorID: dirPortDetails[0],
				PortID:     dirPortDetails[1],
			}
			portKeys = append(portKeys, portKey)
			dirNames += dirPortDetails[0] + "-" + dirPortDetails[1] + "-"
		}
		constComponentLength := len(CSIPrefix) + len(s.opts.ClusterPrefix) + len(PGSuffix) + 2 // for the "-"
		MaxDirNameLength := MaxPortGroupIdentifierLength - constComponentLength
		if len(dirNames) > MaxDirNameLength {
			dirNames = truncateString(dirNames, MaxDirNameLength)
		}
		portGroupName := CSIPrefix + "-" + s.opts.ClusterPrefix + "-" + dirNames + PGSuffix
		_, err = pmaxClient.CreatePortGroup(ctx, symID, portGroupName, portKeys, "SCSI_FC")
		if err != nil {
			return "", fmt.Errorf("Failed to create PortGroup - %s. Error - %s", portGroupName, err.Error())
		}
		csmlog.WithContext(ctx).Debugf("Successfully created Port Group for Fibre Channel with name: %s", portGroupName)
		validPortGroupID = portGroupName
	}
	return validPortGroupID, nil
}

// CreateSnapshot creates a snapshot.
// If Parameters["VolumeIDList"] has a comma separated list of additional volumes, they will be
// snapshotted in a consistency group with the primary volume in CreateSnapshotRequest.SourceVolumeId.
func (s *service) CreateSnapshot(
	ctx context.Context,
	req *csi.CreateSnapshotRequest) (
	*csi.CreateSnapshotResponse, error,
) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "CreateSnapshot",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("CreateSnapshot called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}

	// Get the snapshot name
	snapName := req.GetName()
	if snapName == "" {
		csmlog.WithContext(ctx).Error("Snapshot name cannot be empty")
		return nil, status.Error(codes.InvalidArgument,
			"Snapshot name cannot be empty")
	}

	// Get the snapshot prefix from environment
	maxLength := MaxSnapIdentifierLength - len(s.getClusterPrefix()) - len(CsiVolumePrefix) - 5
	// First get the short snap name
	shortSnapName := truncateString(snapName, maxLength)
	// Form the snapshot identifier using short snap name
	snapID := fmt.Sprintf("%s%s-%s", CsiVolumePrefix, s.getClusterPrefix(), shortSnapName)

	// Validate snapshot volume
	volID := req.GetSourceVolumeId()
	if volID == "" {
		return nil, status.Errorf(codes.InvalidArgument,
			"Source volume ID is required for creating snapshot")
	}
	_, localSymID, localDevID, remoteSymID, remoteDevID, err := s.parseCsiID(volID)
	if err != nil {
		// We couldn't comprehend the identifier.
		csmlog.WithContext(ctx).Error("Could not parse CSI VolumeId: " + volID)
		return nil, status.Error(codes.InvalidArgument,
			"Could not parse CSI VolumeId")
	}
	symID, devID := localSymID, localDevID
	if snapSymID, ok := req.Parameters[SymmetrixIDParam]; ok {
		if snapSymID == remoteSymID {
			symID = remoteSymID
			devID = remoteDevID
		} else if snapSymID != localSymID {
			return nil, status.Error(codes.InvalidArgument, "Symmetrix ID in snapclass parameters doesn't match the volume's symmetrix id")
		}
	}
	csmlog.WithContext(ctx).Infof("Creating the snapshot for volume with id, %s, on array %s", devID, symID)

	pmaxClient, err := s.GetPowerMaxClient(localSymID, remoteSymID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}
	// Check if the volume is not fileSystem
	_, err = pmaxClient.GetFileSystemByID(ctx, symID, volID)
	if err == nil {
		// there is a file system
		return nil, status.Errorf(codes.Unavailable, "snapshot on a NFS volume is not supported")
	}
	// Requires probe
	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		return nil, err
	}

	// check snapshot is licensed
	if err := s.IsSnapshotLicensed(ctx, symID, pmaxClient); err != nil {
		csmlog.WithContext(ctx).Error("Error - " + err.Error())
		// Return NotFound if the array is not being managed
		if errors.Is(err, ErrArrayNotManaged) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	vol, err := pmaxClient.GetVolumeByID(ctx, symID, devID)
	if err != nil {
		csmlog.WithContext(ctx).Error("Could not find device: " + devID)
		return nil, status.Error(codes.InvalidArgument,
			"Could not find source volume on the array")
	}

	snapBytes := int64(vol.CapacityGB * 1024 * 1024 * 1024)

	// Check if snapshot exists on the same source volume for idempotency
	snapInfo, err := pmaxClient.GetSnapshotInfo(ctx, symID, devID, snapID)
	if err == nil && snapInfo.VolumeSnapshotSource != nil {
		snapID = fmt.Sprintf("%s-%s-%s", snapID, symID, devID)
		snapshot := &csi.Snapshot{
			SizeBytes:      snapBytes,
			SnapshotId:     snapID,
			SourceVolumeId: volID, ReadyToUse: true,
			CreationTime: timestamppb.Now(),
		}
		resp := &csi.CreateSnapshotResponse{Snapshot: snapshot}
		return resp, nil
	}

	symDevID := fmt.Sprintf("%s-%s", symID, devID)
	stateID := volumeIDType(symDevID)
	if err := stateID.checkAndUpdatePendingState(&snapshotPendingState); err != nil {
		return nil, err
	}
	defer stateID.clearPending(&snapshotPendingState)

	// log all parameters used in CreateSnapshot call
	fields := map[string]interface{}{
		"CSIRequestID": reqID,
		"SymmetrixID":  symID,
		"SnapshotID":   snapID,
		"DeviceID":     devID,
	}
	csmlog.WithFields(fields).Info("Executing CreateSnapshot with following fields")

	// Create snapshot
	snap, err := s.CreateSnapshotFromVolume(ctx, symID, vol, snapID, 0, reqID, pmaxClient)
	if err != nil {
		if strings.Contains(err.Error(), "The maximum number of sessions has been exceeded for the specified Source device") {
			return nil, status.Errorf(codes.FailedPrecondition, "Failed to create snapshot: %s", err.Error())
		}
		return nil, status.Errorf(codes.Internal, "Failed to create snapshot: %s", err.Error())
	}

	snapID = fmt.Sprintf("%s-%s-%s", snap.SnapshotName, symID, devID)
	// populate response structure
	snapshot := &csi.Snapshot{
		SizeBytes:      snapBytes,
		SnapshotId:     snapID,
		SourceVolumeId: volID,
		ReadyToUse:     true,
		CreationTime:   timestamppb.Now(),
	}
	resp := &csi.CreateSnapshotResponse{Snapshot: snapshot}

	csmlog.WithContext(ctx).Debugf("Created snapshot: SnapshotId %s SourceVolumeId %s CreationTime %s SizeBytes %d",
		snapshot.SnapshotId, snapshot.SourceVolumeId, snapshot.CreationTime.AsTime().Format(time.RFC3339Nano), snapshot.SizeBytes)
	return resp, nil
}

// DeleteSnapshot deletes a snapshot
func (s *service) DeleteSnapshot(
	ctx context.Context,
	req *csi.DeleteSnapshotRequest) (
	*csi.DeleteSnapshotResponse, error,
) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "DeleteSnapshot",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("DeleteSnapshot called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}

	// Validate snapshot volume
	id := req.GetSnapshotId()
	if id == "" {
		return nil, status.Errorf(codes.InvalidArgument, "Snapshot ID to be deleted is required")
	}
	snapID, symID, devID, _, _, err := s.parseCsiID(id)
	if err != nil {
		// We couldn't comprehend the identifier.
		csmlog.WithContext(ctx).Error("Could not parse CSI snapshot identifier: " + id)
		return nil, status.Error(codes.InvalidArgument, "Snapshot name is not in supported format")
	}
	pmaxClient, err := s.GetPowerMaxClient(symID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}

	// Requires probe
	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		return nil, err
	}

	// check snapshot is licensed
	if err := s.IsSnapshotLicensed(ctx, symID, pmaxClient); err != nil {
		csmlog.WithContext(ctx).Error("Error - " + err.Error())
		// Return NotFound if the array is not being managed
		if errors.Is(err, ErrArrayNotManaged) {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	// Idempotency check
	snapInfo, err := pmaxClient.GetSnapshotInfo(ctx, symID, devID, snapID)
	if err != nil {
		// Unisphere returns "not found"
		// when the snapshot is not found for Juniper ucode(10.0)
		if strings.Contains(err.Error(), "not found") {
			return &csi.DeleteSnapshotResponse{}, nil
		}
		// Snapshot to be deleted couldn't be found in the system.
		csmlog.WithContext(ctx).Errorf("GetSnapshotInfo() failed with error (%s) for snapshot (%s)", err.Error(), snapID)
		return nil, status.Errorf(codes.Internal,
			"GetSnapshotInfo() failed with error (%s) for snapshot (%s)", err.Error(), snapID)
	}
	// Unisphere return success and an empty object
	// when the snapshot is not found for Foxtail ucode(9.1)
	if snapInfo.VolumeSnapshotSource == nil {
		return &csi.DeleteSnapshotResponse{}, nil
	}

	symDevID := fmt.Sprintf("%s-%s", symID, devID)
	stateID := volumeIDType(symDevID)
	if err := stateID.checkAndUpdatePendingState(&snapshotPendingState); err != nil {
		return nil, err
	}
	defer stateID.clearPending(&snapshotPendingState)

	// log all parameters used in DeleteSnapshot call
	fields := map[string]interface{}{
		"SymmetrixID":    symID,
		"SnapshotName":   snapID,
		"SourceDeviceID": devID,
		"CSIRequestID":   reqID,
	}
	csmlog.WithFields(fields).Info("Executing DeleteSnapshot with following fields")

	lockHandle := fmt.Sprintf("%s%s", devID, symID)
	lockNum, err := RequestLock(lockHandle, reqID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to acquire lock: %v", err)
	}
	defer ReleaseLock(lockHandle, reqID, lockNum)
	err = s.UnlinkAndTerminate(ctx, symID, devID, snapID, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Error("Error - " + err.Error())
		return nil, status.Error(codes.Internal, err.Error())
	}
	csmlog.WithContext(ctx).Debugf("Deleted snapshot for SnapshotId (%s) and SourceVolumeId (%s)", snapID, devID)
	return &csi.DeleteSnapshotResponse{}, nil
}

// mergeStringMaps copies the additional key/value pairs into the base string map.
func mergeStringMaps(base map[string]string, additional map[string]string) map[string]string {
	result := make(map[string]string)
	if base != nil {
		for k, v := range base {
			result[k] = v
		}
	}
	if additional != nil {
		for k, v := range additional {
			result[k] = v
		}
	}
	return result
}

// ControllerExpandVolume expands a CSI volume on the Pmax array
func (s *service) ControllerExpandVolume(
	ctx context.Context, req *csi.ControllerExpandVolumeRequest) (
	*csi.ControllerExpandVolumeResponse, error,
) {
	start := time.Now()
	defer func() {
		csmlog.WithContext(ctx).WithFields(csmlog.Fields{
			csmlog.FieldOperation: "ControllerExpandVolume",
			csmlog.FieldProtocol:  s.opts.TransportProtocol,
		}).TrackDuration(start).Infof("ControllerExpandVolume completed")
	}()
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "ControllerExpandVolume",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("ControllerExpandVolume called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}

	id := req.GetVolumeId()
	_, symID, devID, _, _, err := s.parseCsiID(id)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("Invalid volumeid: %s", id)
		return nil, status.Errorf(codes.InvalidArgument, "Invalid volume id: %s", id)
	}
	pmaxClient, err := s.GetPowerMaxClient(symID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}

	// Requires probe
	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		return nil, err
	}

	// Check if ExpandVolume request has CapacityRange set
	if req.CapacityRange == nil {
		err = fmt.Errorf("Invalid argument - CapacityRange not set")
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if accTypeIsNFS([]*csi.VolumeCapability{req.VolumeCapability}) {
		newSizeInMib := req.CapacityRange.GetRequiredBytes() / MiBSizeInBytes
		return file.ExpandFileSystem(ctx, reqID, symID, devID, newSizeInMib, pmaxClient)
	}

	symID, devID, vol, err := s.GetVolumeByID(ctx, id, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("GetVolumeByID failed with (%s) for devID (%s)", err.Error(), devID)
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	volName := vol.VolumeIdentifier

	// Get the required capacity in cylinders
	requestedSize, err := s.validateVolSize(ctx, req.CapacityRange, "", "", pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("Failed to validate volume size (%s). Error(%s)", devID, err.Error())
		return nil, status.Error(codes.Internal, err.Error())
	}

	// Check if volume is replicated and has RDF info
	var rdfGNo int
	if len(vol.RDFGroupIDList) > 0 {
		rdfGNo = vol.RDFGroupIDList[0].RDFGroupNumber
	}
	// log all parameters used in ExpandVolume call
	fields := map[string]interface{}{
		"RequestID":     reqID,
		"SymmetrixID":   symID,
		"VolumeName":    volName,
		"DeviceID":      devID,
		"RequestedSize": requestedSize,
		"RDF group":     rdfGNo,
	}
	csmlog.WithFields(fields).Info("Executing ExpandVolume with following fields")

	allocatedSize := vol.CapacityCYL

	if requestedSize < allocatedSize {
		csmlog.WithContext(ctx).Errorf("Attempting to shrink size of volume (%s) from (%d) CYL to (%d) CYL",
			volName, allocatedSize, requestedSize)
		return nil, status.Error(codes.InvalidArgument,
			"Attempting to shrink the volume size - unsupported operation")
	}
	if requestedSize == allocatedSize {
		csmlog.WithContext(ctx).Infof("Idempotent call detected for volume (%s) with requested size (%d) CYL and allocated size (%d) CYL",
			volName, requestedSize, allocatedSize)
		return &csi.ControllerExpandVolumeResponse{
			CapacityBytes:         int64(allocatedSize) * cylinderSizeInBytes,
			NodeExpansionRequired: true,
		}, nil
	}

	// Expand the volume
	vol, err = pmaxClient.ExpandVolume(ctx, symID, devID, rdfGNo, requestedSize)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("Failed to execute ExpandVolume() with error (%s)", err.Error())
		return nil, status.Error(codes.Internal, err.Error())
	}
	// return the response with NodeExpansionRequired = true, so that CO could call
	// NodeExpandVolume subsequently
	csiResp := &csi.ControllerExpandVolumeResponse{
		CapacityBytes:         int64(vol.CapacityCYL) * cylinderSizeInBytes,
		NodeExpansionRequired: true,
	}
	return csiResp, nil
}

// MarkVolumeForDeletion renames the volume with deletion prefix and sends a
// request to deletion_worker queue
func (s *service) MarkVolumeForDeletion(ctx context.Context, symID string, vol *types.Volume, pmaxClient pmax.Pmax) error {
	if vol == nil {
		return fmt.Errorf("MarkVolumeForDeletion: Null volume object")
	}
	oldVolName := vol.VolumeIdentifier
	// Rename the volume to mark it for deletion
	newVolName := fmt.Sprintf("%s%s", DeletionPrefix, oldVolName)
	if len(newVolName) > MaxVolIdentifierLength {
		newVolName = newVolName[:MaxVolIdentifierLength]
	}
	vol, err := pmaxClient.RenameVolume(ctx, symID, vol.VolumeID, newVolName)
	if err != nil || vol == nil {
		return fmt.Errorf("MarkVolumeForDeletion: Failed to rename volume %s", oldVolName)
	}
	/*
		// Fetch the uCode version details
		isPostElmSR, err := s.isPostElmSR(symID)
		if err != nil {
			return fmt.Errorf("Failed to get symmetrix uCode version details")
		}
	*/
	err = s.deletionWorker.QueueDeviceForDeletion(vol.VolumeID, vol.VolumeIdentifier, symID)
	if err != nil {
		return err
	}
	csmlog.WithContext(ctx).Infof("Request dispatched to delete worker thread for %s/%s", vol.VolumeID, symID)
	return nil
}

// GetProtectedStorageGroupID returns selected protected SG based on filter and a list of SG
func (s *service) GetProtectedStorageGroupID(storageGroupIDList []string, filter string) string {
	var protectionGroupID string
	for _, sg := range storageGroupIDList {
		if strings.Contains(sg, csiPrefix) && strings.Contains(sg, filter) {
			protectionGroupID = sg
			break
		}
	}
	return protectionGroupID
}

func (s *service) CreateStorageProtectionGroup(ctx context.Context, req *csiext.CreateStorageProtectionGroupRequest) (*csiext.CreateStorageProtectionGroupResponse, error) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "CreateStorageProtectionGroup",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("CreateStorageProtectionGroup called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}
	id := req.GetVolumeHandle()
	_, symID, _, _, _, err := s.parseCsiID(id)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("Invalid volumeid: %s", id)
		return nil, status.Errorf(codes.InvalidArgument, "Invalid volume id: %s", id)
	}
	pmaxClient, err := s.GetPowerMaxClient(symID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}

	// Requires probe
	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		return nil, err
	}

	symID, devID, vol, err := s.GetVolumeByID(ctx, id, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("GetVolumeByID failed with (%s) for devID (%s)", err.Error(), devID)
		return nil, err
	}
	// Get the parameters
	params := req.GetParameters()
	localRDFGroup := params[path.Join(s.opts.ReplicationPrefix, LocalRDFGroupParam)]
	remoteSymID := params[path.Join(s.opts.ReplicationPrefix, RemoteSymIDParam)]
	repMode := params[path.Join(s.opts.ReplicationPrefix, ReplicationModeParam)]
	remoteRDFGroup := params[path.Join(s.opts.ReplicationPrefix, RemoteRDFGroupParam)]

	if len(localRDFGroup) < 1 {
		localRDFGroup = strconv.Itoa(vol.RDFGroupIDList[0].RDFGroupNumber)
	}
	remoteVolumeID, rmRDFG, err := s.GetRemoteVolumeID(ctx, symID, localRDFGroup, devID, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("GetRemoteVolumeID failed with (%s) for devID (%s)", err.Error(), devID)
		return nil, err
	}
	if len(remoteRDFGroup) < 1 {
		remoteRDFGroup = rmRDFG
	}

	// log all parameters used in CreateStorageProtectionGroup call
	fields := map[string]interface{}{
		"RequestID":         reqID,
		"SymmetrixID":       symID,
		"VolumeName":        vol.VolumeIdentifier,
		"DeviceID":          devID,
		"RemoteDeviceID":    remoteVolumeID,
		"LocalSRDFG":        localRDFGroup,
		"RemoteSRDFG":       remoteRDFGroup,
		"RemoteSymmetrixID": remoteSymID,
		"ReplicationMode":   repMode,
	}
	csmlog.WithFields(fields).Info("Executing CreateStorageProtectionGroup with following fields")

	// localProtectionGroupID refers to local protected storage group having local volume
	localProtectionGroupID := s.GetProtectedStorageGroupID(vol.StorageGroupIDList, localRDFGroup+"-"+repMode)
	if localProtectionGroupID == "" {
		errorMsg := fmt.Sprintf("CreateStorageProtectionGroup failed with (%s) for devID (%s)", "Failed to find protected local storage group", devID)
		csmlog.WithContext(ctx).Error(errorMsg)
		return nil, status.Error(codes.InvalidArgument, errorMsg)
	}
	remoteVol, err := pmaxClient.GetVolumeByID(ctx, remoteSymID, remoteVolumeID)
	if err != nil {
		if strings.Contains(err.Error(), cannotBeFound) {
			return nil, status.Errorf(codes.NotFound,
				"Volume not found (Array: %s, Volume: %s)status %s",
				remoteSymID, remoteVolumeID, err.Error())
		}
		return nil, status.Errorf(codes.Internal,
			"failure checking volume (Array: %s, Volume: %s)status %s",
			remoteSymID, remoteVolumeID, err.Error())
	}
	// remoteProtectionGroupID refers to remote protected storage group having remote volume
	remoteProtectionGroupID := s.GetProtectedStorageGroupID(remoteVol.StorageGroupIDList, remoteRDFGroup+"-"+repMode)
	if remoteProtectionGroupID == "" {
		errorMsg := fmt.Sprintf("CreateStorageProtectionGroup failed with (%s) for devID (%s)", "Failed to find protected remote storage group", remoteVolumeID)
		csmlog.WithContext(ctx).Error(errorMsg)
		return nil, status.Error(codes.InvalidArgument, errorMsg)
	}
	localParams := map[string]string{
		path.Join(s.opts.ReplicationContextPrefix, SymmetrixIDParam):     symID,
		path.Join(s.opts.ReplicationContextPrefix, LocalRDFGroupParam):   localRDFGroup,
		path.Join(s.opts.ReplicationContextPrefix, RemoteSymIDParam):     remoteSymID,
		path.Join(s.opts.ReplicationContextPrefix, RemoteRDFGroupParam):  remoteRDFGroup,
		path.Join(s.opts.ReplicationContextPrefix, ReplicationModeParam): repMode,
	}
	remoteParams := map[string]string{
		path.Join(s.opts.ReplicationContextPrefix, SymmetrixIDParam):     remoteSymID,
		path.Join(s.opts.ReplicationContextPrefix, LocalRDFGroupParam):   remoteRDFGroup,
		path.Join(s.opts.ReplicationContextPrefix, RemoteSymIDParam):     symID,
		path.Join(s.opts.ReplicationContextPrefix, RemoteRDFGroupParam):  localRDFGroup,
		path.Join(s.opts.ReplicationContextPrefix, ReplicationModeParam): repMode,
	}
	pgStatus, err := s.getStorageProtectionGroupStatus(ctx, localProtectionGroupID, reqID, localParams)
	if err != nil {
		// Ignore the error for now, status should get updated in a future monitoring call
		csmlog.WithContext(ctx).Warnf("failed to get status for SG: %s, error: %s. continuing", localProtectionGroupID, err.Error())
	}
	// found both SGs, return response
	csiExtResp := &csiext.CreateStorageProtectionGroupResponse{
		LocalProtectionGroupId:          localProtectionGroupID,
		RemoteProtectionGroupId:         remoteProtectionGroupID,
		LocalProtectionGroupAttributes:  localParams,
		RemoteProtectionGroupAttributes: remoteParams,
		Status:                          pgStatus,
	}
	return csiExtResp, nil
}

func (s *service) CreateRemoteVolume(ctx context.Context, req *csiext.CreateRemoteVolumeRequest) (*csiext.CreateRemoteVolumeResponse, error) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "CreateRemoteVolume",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("CreateRemoteVolume called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}
	id := req.GetVolumeHandle()
	_, symID, _, _, _, err := s.parseCsiID(id)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("Invalid volumeid: %s", id)
		return nil, status.Errorf(codes.InvalidArgument, "Invalid volume id: %s", id)
	}
	pmaxClient, err := s.GetPowerMaxClient(symID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}
	// Requires probe
	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		return nil, err
	}

	symID, devID, vol, err := s.GetVolumeByID(ctx, id, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("GetVolumeByID failed with (%s) for devID (%s)", err.Error(), devID)
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	// Get the parameters
	params := req.GetParameters()
	localRDFGroup := params[path.Join(s.opts.ReplicationPrefix, LocalRDFGroupParam)]
	remoteSymID := params[path.Join(s.opts.ReplicationPrefix, RemoteSymIDParam)]
	repMode := params[path.Join(s.opts.ReplicationPrefix, ReplicationModeParam)]
	remoteServiceLevel := params[path.Join(s.opts.ReplicationPrefix, RemoteServiceLevelParam)]
	remoteSRPID := params[path.Join(s.opts.ReplicationPrefix, RemoteSRPParam)]
	remoteRDFGroup := params[path.Join(s.opts.ReplicationPrefix, RemoteRDFGroupParam)]

	// get HostIOLimits for the storage group
	hostLimitName := ""
	hostMBsec := ""
	hostIOsec := ""
	hostDynDistribution := ""
	if params[HostLimitName] != "" {
		hostLimitName = params[HostLimitName]
	}
	if params[HostIOLimitMBSec] != "" {
		hostMBsec = params[HostIOLimitMBSec]
	}
	if params[HostIOLimitIOSec] != "" {
		hostIOsec = params[HostIOLimitIOSec]
	}
	if params[DynamicDistribution] != "" {
		hostDynDistribution = params[DynamicDistribution]
	}

	applicationPrefix := ""
	if params[ApplicationPrefixParam] != "" {
		applicationPrefix = params[ApplicationPrefixParam]
	}
	thick := params[ThickVolumesParam]
	// Storage (resource) Pool. Validate it against exist Pools
	err = s.validateStoragePoolID(ctx, remoteSymID, remoteSRPID, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Errorf(codes.InvalidArgument, "%s", err.Error())
	}

	// Validate Remote SLO
	found := false
	for _, val := range validSLO {
		if remoteServiceLevel == val {
			found = true
		}
	}
	if !found {
		csmlog.WithContext(ctx).Error("An invalid Remote Service Level parameter was specified")
		return nil, status.Errorf(codes.InvalidArgument, "An invalid Remote Service Level parameter was specified")
	}
	// check if localRDFGroup is present in req, else fetch it from volume context
	if len(localRDFGroup) < 1 {
		localRDFGroup = strconv.Itoa(vol.RDFGroupIDList[0].RDFGroupNumber)
	}
	remoteVolumeID, rmRDFG, err := s.GetRemoteVolumeID(ctx, symID, localRDFGroup, devID, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("GetRemoteVolumeID failed with (%s) for devID (%s)", err.Error(), devID)
		return nil, err
	}
	if len(remoteRDFGroup) < 1 {
		remoteRDFGroup = rmRDFG
	}

	// Check existence of Storage Group and create if necessary on R2.
	var remoteStorageGroupName string
	if applicationPrefix == "" {
		remoteStorageGroupName = fmt.Sprintf("%s-%s-%s-%s-SG", CSIPrefix, s.getClusterPrefix(),
			remoteServiceLevel, remoteSRPID)
	} else {
		remoteStorageGroupName = fmt.Sprintf("%s-%s-%s-%s-%s-SG", CSIPrefix, s.getClusterPrefix(),
			applicationPrefix, remoteServiceLevel, remoteSRPID)
	}
	if hostLimitName != "" {
		remoteStorageGroupName = fmt.Sprintf("%s-%s", remoteStorageGroupName, hostLimitName)
	}
	sg, err := pmaxClient.GetStorageGroup(ctx, remoteSymID, remoteStorageGroupName)
	if err != nil || sg == nil {
		csmlog.WithContext(ctx).Debug(fmt.Sprintf("Unable to find storage group: %s", remoteStorageGroupName))
		hostLimitsParam := &types.SetHostIOLimitsParam{
			HostIOLimitMBSec:    hostMBsec,
			HostIOLimitIOSec:    hostIOsec,
			DynamicDistribution: hostDynDistribution,
		}
		optionalPayload := make(map[string]interface{})
		optionalPayload[HostLimits] = hostLimitsParam
		if *hostLimitsParam == (types.SetHostIOLimitsParam{}) {
			optionalPayload = nil
		}
		_, err := pmaxClient.CreateStorageGroup(ctx, remoteSymID, remoteStorageGroupName, remoteSRPID,
			remoteServiceLevel, thick == "true", optionalPayload)
		if err != nil {
			csmlog.WithContext(ctx).Errorf("Error: (%s) creating storage group on R2 (%s): ", err.Error(), remoteSymID)
			return nil, status.Errorf(codes.Internal, "Error creating storage group: %s", err.Error())
		}
	}

	// log all parameters used in CreateRemoteVolume call
	fields := map[string]interface{}{
		"RequestID":            reqID,
		"SymmetrixID":          symID,
		"VolumeName":           vol.VolumeIdentifier,
		"DeviceID":             devID,
		"RemoteDeviceID":       remoteVolumeID,
		"LocalSRDFG":           localRDFGroup,
		"RemoteSRDFG":          remoteRDFGroup,
		"RemoteSymmetrixID":    remoteSymID,
		"ReplicationMode":      repMode,
		"RemoteServiceLevel":   remoteServiceLevel,
		"RemoteSRPID":          remoteSRPID,
		"RemoteStorageGroupID": remoteStorageGroupName,
	}
	csmlog.WithFields(fields).Info("Executing CreateRemoteVolume with following fields")

	remoteVol, err := pmaxClient.GetVolumeByID(ctx, remoteSymID, remoteVolumeID)
	if err != nil {
		if strings.Contains(err.Error(), cannotBeFound) {
			return nil, status.Errorf(codes.NotFound,
				"Volume not found (Array: %s, Volume: %s)status %s",
				remoteSymID, remoteVolumeID, err.Error())
		}
		return nil, status.Errorf(codes.Internal,
			"failure checking volume (Array: %s, Volume: %s)status %s",
			remoteSymID, remoteVolumeID, err.Error())
	}

	remoteProtectionGroupID := s.GetProtectedStorageGroupID(remoteVol.StorageGroupIDList, remoteRDFGroup+"-"+repMode)
	if remoteProtectionGroupID == "" {
		errorMsg := fmt.Sprintf("CreateRemoteVolume failed with (%s) for devID (%s)", "Failed to find protected remote storage group", remoteVolumeID)
		csmlog.WithContext(ctx).Error(errorMsg)
		return nil, status.Error(codes.InvalidArgument, errorMsg)
	}

	// RESET SRP of Protected SG on remote array
	r2PSG, err := pmaxClient.GetStorageGroup(ctx, remoteSymID, remoteProtectionGroupID)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("Failed to fetch remote PSG details: %s", err.Error())
		return nil, status.Errorf(codes.Internal, "Failed to fetch remote PSG details %s", err.Error())
	}
	if r2PSG.SRP != "" && r2PSG.SRP != "NONE" {
		resetSRPPayload := &types.UpdateStorageGroupPayload{
			EditStorageGroupActionParam: types.EditStorageGroupActionParam{
				EditStorageGroupSRPParam: &types.EditStorageGroupSRPParam{
					SRPID: "NONE",
				},
			},
			ExecutionOption: types.ExecutionOptionSynchronous,
		}
		err = pmaxClient.UpdateStorageGroupS(ctx, remoteSymID, remoteProtectionGroupID, resetSRPPayload)
		if err != nil {
			csmlog.WithContext(ctx).Errorf("Failed to Update Remote SG SRP to NONE: %s", err.Error())
			return nil, status.Errorf(codes.Internal, "Failed to Update Remote SG SRP to NONE: %s", err.Error())
		}
	}

	// Add the remote volume to remote default SG if not present
	if len(remoteVol.StorageGroupIDList) < 2 {
		err = pmaxClient.AddVolumesToStorageGroupS(ctx, remoteSymID, remoteStorageGroupName, true, remoteVolumeID)
		if err != nil {
			csmlog.WithContext(ctx).Error(fmt.Sprintf("Could not add volume in SG on R2: %s: %s", remoteVolumeID, err.Error()))
			return nil, status.Errorf(codes.Internal, "Could not add volume in SG on R2: %s: %s", remoteVolumeID, err.Error())
		}
	}

	// Set the volume identifier on the remote volume to be same as local volume
	if remoteVol.VolumeIdentifier == "" {
		remoteVol, err = pmaxClient.RenameVolume(ctx, remoteSymID, remoteVol.VolumeID, vol.VolumeIdentifier)
		errorMsg := ""
		if err != nil {
			errorMsg = err.Error()
		}
		if err != nil || vol == nil {
			return nil, status.Errorf(codes.InvalidArgument, "RenameRemoteVolume: Failed to rename volume %s %s", remoteVolumeID, errorMsg)
		}
	}

	// Set the volume context for the response
	volContext := map[string]string{
		CapacityGB:   fmt.Sprintf("%.2f", vol.CapacityGB),
		StorageGroup: remoteStorageGroupName,
		path.Join(s.opts.ReplicationContextPrefix, "LocalProtectionGroupID"): remoteProtectionGroupID,
		path.Join(s.opts.ReplicationContextPrefix, SymmetrixIDParam):         remoteSymID,
		ServiceLevelParam:  remoteServiceLevel,
		LocalRDFGroupParam: remoteRDFGroup,
		path.Join(s.opts.ReplicationContextPrefix, RemoteSymIDParam): symID,
		RemoteRDFGroupParam: localRDFGroup,
		path.Join(s.opts.ReplicationContextPrefix, ReplicationModeParam): repMode,
	}

	csiExtResp := &csiext.CreateRemoteVolumeResponse{
		RemoteVolume: &csiext.Volume{
			CapacityBytes: int64(remoteVol.CapacityCYL * cylinderSizeInBytes),
			VolumeId:      fmt.Sprintf("%s-%s-%s", remoteVol.VolumeIdentifier, remoteSymID, remoteVol.VolumeID),
			VolumeContext: volContext,
		},
	}
	return csiExtResp, nil
}

func (s *service) DeleteStorageProtectionGroup(ctx context.Context, req *csiext.DeleteStorageProtectionGroupRequest) (*csiext.DeleteStorageProtectionGroupResponse, error) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "DeleteStorageProtectionGroup",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("DeleteStorageProtectionGroup called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}
	protectionGroupID := req.GetProtectionGroupId()
	localParams := req.GetProtectionGroupAttributes()
	symID := localParams[path.Join(s.opts.ReplicationContextPrefix, SymmetrixIDParam)]
	pmaxClient, err := s.GetPowerMaxClient(symID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}
	// Requires probe
	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		return nil, err
	}
	sg, err := pmaxClient.GetProtectedStorageGroup(ctx, symID, protectionGroupID)
	if err != nil {
		if strings.Contains(err.Error(), cannotBeFound) || strings.Contains(err.Error(), errorNotFound) {
			// The protected storage group is already deleted
			csmlog.WithContext(ctx).Info(fmt.Sprintf("DeleteStorageProtectionGroup: Could not find protected SG: %s on SymID: %s so assume it's already deleted", protectionGroupID, symID))
			return &csiext.DeleteStorageProtectionGroupResponse{}, nil
		}
		csmlog.WithContext(ctx).Errorf("GetProtectedStorageGroup failed for (%s):(%s)", protectionGroupID, err.Error())
		return nil, status.Errorf(codes.Internal, "GetProtectedStorageGroup failed for (%s):(%s)", protectionGroupID, err.Error())
	}
	if sg.NumDevicesNonGk > 0 {
		csmlog.WithContext(ctx).Errorf("Can't delete protection group: (%s) as it is not empty", protectionGroupID)
		return nil, status.Errorf(codes.FailedPrecondition, "Can't delete protection group: (%s) as it is not empty", protectionGroupID)
	}
	// log all parameters used in DeleteStorageProtectionGroup call
	fields := map[string]interface{}{
		"RequestID":         reqID,
		"SymmetrixID":       symID,
		"ProtectionGroupID": protectionGroupID,
	}
	csmlog.WithFields(fields).Info("Executing DeleteStorageGroup with following fields")

	err = pmaxClient.DeleteStorageGroup(ctx, symID, protectionGroupID)
	if err != nil {
		csmlog.WithContext(ctx).Errorf(" DeleteStorageGroup failed for (%s) with (%s)", protectionGroupID, err.Error())
		return nil, status.Errorf(codes.Internal, " DeleteStorageGroup failed for (%s) with (%s)", protectionGroupID, err.Error())
	}
	return &csiext.DeleteStorageProtectionGroupResponse{}, nil
}

// DeleteLocalVolume deletes the backend volume on the storage array.
func (s *service) DeleteLocalVolume(ctx context.Context,
	req *csiext.DeleteLocalVolumeRequest,
) (*csiext.DeleteLocalVolumeResponse, error) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "DeleteLocalVolume",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("DeleteLocalVolume called")

	id := req.GetVolumeHandle()
	volName, symID, devID, _, _, err := s.parseCsiID(id)
	if err != nil {
		// We couldn't comprehend the identifier.
		csmlog.WithContext(ctx).Info("Could not parse CSI VolumeId: " + id)
		return &csiext.DeleteLocalVolumeResponse{}, status.Error(codes.InvalidArgument, "Could not parse CSI VolumeId")
	}
	pmaxClient, err := s.GetPowerMaxClient(symID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}
	volumeID := volumeIDType(id)
	if err := volumeID.checkAndUpdatePendingState(&controllerPendingState); err != nil {
		return nil, err
	}
	defer volumeID.clearPending(&controllerPendingState)

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}

	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		csmlog.WithContext(ctx).Error("Failed to probe with erro: " + err.Error())
		return nil, err
	}
	err = s.deleteVolume(ctx, reqID, symID, volName, devID, id, pmaxClient)
	if err != nil {
		return nil, err
	}
	return &csiext.DeleteLocalVolumeResponse{}, nil
}

func addMetaData(params map[string]string) map[string][]string {
	// CSI specific metadata header for authorization
	csmlog.Debug("Creating meta data for HTTP header")
	headerMetadata := make(map[string][]string)
	if _, ok := params[CSIPersistentVolumeName]; ok {
		headerMetadata[HeaderPersistentVolumeName] = []string{params[CSIPersistentVolumeName]}
	}

	if _, ok := params[CSIPersistentVolumeClaimName]; ok {
		headerMetadata[HeaderPersistentVolumeClaimName] = []string{params[CSIPersistentVolumeClaimName]}
	}

	if _, ok := params[CSIPVCNamespace]; ok {
		headerMetadata[HeaderPersistentVolumeClaimNamespace] = []string{params[CSIPVCNamespace]}
	}
	return headerMetadata
}

func (s *service) ControllerGetVolume(ctx context.Context, req *csi.ControllerGetVolumeRequest) (*csi.ControllerGetVolumeResponse, error) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "ControllerGetVolume",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("ControllerGetVolume called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}
	id := req.GetVolumeId()
	volName, symID, devID, _, _, err := s.parseCsiID(id)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("Invalid volumeid: %s", id)
		return nil, status.Errorf(codes.InvalidArgument, "Invalid volume id: %s", id)
	}
	pmaxClient, err := s.GetPowerMaxClient(symID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}

	// Requires probe
	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		return nil, err
	}

	fields := map[string]interface{}{
		"RequestID":   reqID,
		"SymmetrixID": symID,
		"VolumeName":  volName,
		"DeviceID":    devID,
	}
	csmlog.WithFields(fields).Info("Executing ControllerGetVolume with following fields")

	symID, devID, vol, err := s.GetVolumeByID(ctx, id, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("GetVolumeByID failed with (%s) for devID (%s)", err.Error(), devID)
		return &csi.ControllerGetVolumeResponse{
			Volume: nil,
			Status: &csi.ControllerGetVolumeResponse_VolumeStatus{
				VolumeCondition: &csi.VolumeCondition{
					Abnormal: true,
					Message:  fmt.Sprintf("error in getting volume (%s): (%s)", devID, err.Error()),
				},
			},
		}, nil
	}

	volResp := s.getCSIVolume(vol)

	// Check if volume is in degraded Metro state and set VolumeCondition
	// A volume is degraded if it has Metro replication but the RDF state is not ActiveActive/ActiveBias
	var volumeCondition *csi.VolumeCondition
	if len(vol.StorageGroupIDList) >= 2 && s.isMetroSiteFailureHandlingEnabled() {
		// Check if this is a Metro volume by looking at the storage groups
		for _, sgID := range vol.StorageGroupIDList {
			if strings.Contains(sgID, "Metro") || strings.Contains(sgID, "metro") {
				// This is a Metro volume - check RDF state
				rdfGroupNo := extractRDFGroupFromSG(sgID)
				if rdfGroupNo != "" {
					rdfInfo, rdfErr := pmaxClient.GetStorageGroupRDFInfo(ctx, symID, sgID, rdfGroupNo)
					if rdfErr == nil && len(rdfInfo.States) > 0 {
						state := rdfInfo.States[0]
						// If state is Suspended or not ActiveActive/ActiveBias, volume is degraded
						if state != "ActiveActive" && state != "ActiveBias" {
							volumeCondition = &csi.VolumeCondition{
								Abnormal: true,
								Message:  fmt.Sprintf("Volume is in degraded Metro state (RDF state: %s). Site failure handling is enabled; automatic recovery will occur when the remote array becomes reachable.", state),
							}
							csmlog.WithContext(ctx).Warnf("ControllerGetVolume: volume %s is in degraded Metro state (RDF state: %s)", id, state)
						}
					}
				}
				break // Only need to check one Metro SG
			}
		}
	}

	if len(vol.StorageGroupIDList) < 2 {
		return &csi.ControllerGetVolumeResponse{
			Volume: volResp,
			Status: &csi.ControllerGetVolumeResponse_VolumeStatus{
				VolumeCondition: &csi.VolumeCondition{
					Abnormal: false,
					Message:  fmt.Sprintf("volume (%s) is not published", devID),
				},
			},
		}, nil
	}
	// fetch node ID's published
	var nodeIDs []string
	for _, sgID := range vol.StorageGroupIDList {
		if strings.Contains(sgID, "no-srp") {
			// fetch the SG details, and see if masking view is present
			sg, err := pmaxClient.GetStorageGroup(ctx, symID, sgID)
			if err != nil {
				csmlog.WithContext(ctx).Errorf("GetStorageGroup failed with (%s) for devID (%s) sgID (%s)", err.Error(), devID, sgID)
				return &csi.ControllerGetVolumeResponse{
					Volume: nil,
					Status: &csi.ControllerGetVolumeResponse_VolumeStatus{
						VolumeCondition: &csi.VolumeCondition{
							Abnormal: true,
							Message:  fmt.Sprintf("error in getting SG masking view details (%s): (%s)", devID, err.Error()),
						},
					},
				}, nil
			}
			for _, mv := range sg.MaskingView {
				hostID := getHostIDFromMaskingView(mv)
				nodeIDs = append(nodeIDs, hostID)
			}
		}
	}
	// Set the volume condition if it was set during Metro state check
	if volumeCondition != nil {
		return &csi.ControllerGetVolumeResponse{
			Volume: volResp,
			Status: &csi.ControllerGetVolumeResponse_VolumeStatus{
				PublishedNodeIds: nodeIDs,
				VolumeCondition:  volumeCondition,
			},
		}, nil
	}
	return &csi.ControllerGetVolumeResponse{
		Volume: volResp,
		Status: &csi.ControllerGetVolumeResponse_VolumeStatus{
			PublishedNodeIds: nodeIDs,
			VolumeCondition: &csi.VolumeCondition{
				Abnormal: false,
				Message:  "Volume is available",
			},
		},
	}, nil
}

// getHostIDFromMaskingView will return hostID from the given maskingview
// maskingview is CsiMVPrefix-ClusterPrefix-nodeID, eg. csi-mv-ABC-node1
func getHostIDFromMaskingView(maskingView string) string {
	subParts := strings.SplitAfterN(maskingView, "-", 4)
	return subParts[3]
}

// extractRDFGroupFromSG extracts the RDF group number from a Metro storage group name
// Format: csi-rep-sg-<namespace>-<rdfGroupNo>-Metro
func extractRDFGroupFromSG(sgName string) string {
	parts := strings.Split(sgName, "-")
	for i, part := range parts {
		if part == "Metro" && i > 0 {
			// The part before "Metro" should be the RDF group number
			if i > 0 {
				return parts[i-1]
			}
		}
	}
	return ""
}

func (s *service) ExecuteAction(ctx context.Context, req *csiext.ExecuteActionRequest) (*csiext.ExecuteActionResponse, error) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "ExecuteAction",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("ExecuteAction called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}
	protectionGroupID := req.GetProtectionGroupId()
	action := req.GetAction().GetActionTypes()
	localParams := req.GetProtectionGroupAttributes()
	symID := localParams[path.Join(s.opts.ReplicationContextPrefix, SymmetrixIDParam)]
	rDFGroup := localParams[path.Join(s.opts.ReplicationContextPrefix, LocalRDFGroupParam)]
	repMode := localParams[path.Join(s.opts.ReplicationContextPrefix, ReplicationModeParam)]
	pmaxClient, err := symmetrix.GetPowerMaxClient(symID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}
	// Requires probe
	if err := s.requireProbe(ctx, pmaxClient); err != nil {
		return nil, err
	}
	// log all parameters used in ExecuteAction call
	fields := map[string]interface{}{
		"RequestID":             reqID,
		"SymmetrixID":           symID,
		"ProtectedStorageGroup": protectionGroupID,
		"LocalSRDFG":            rDFGroup,
		"ReplicationMode":       repMode,
		"Action":                action,
	}
	csmlog.WithFields(fields).Info("Executing ExecuteAction with following fields")
	actionType, toLocal := getActionString(action)
	var psg *types.StorageGroupRDFG
	idempotent := false
	if repMode == Async || repMode == Sync {
		switch actionType {
		case FailOver:
			withoutSwap := false
			force := false
			if strings.Contains(action.String(), "WITHOUT_SWAP") {
				withoutSwap = true
			}
			if strings.Contains(action.String(), "UNPLANNED") {
				force = true
			}
			idempotent, psg, err = s.Failover(ctx, symID, protectionGroupID, rDFGroup, pmaxClient, toLocal, force, withoutSwap)
			if err != nil {
				return nil, err
			}
		case FailBack:
			idempotent, psg, err = s.Failback(ctx, symID, protectionGroupID, rDFGroup, pmaxClient, toLocal)
			if err != nil {
				return nil, err
			}
		case Swap:
			idempotent, psg, err = s.Swap(ctx, symID, protectionGroupID, rDFGroup, pmaxClient, toLocal)
			if err != nil {
				return nil, err
			}
		case Reprotect:
			idempotent, psg, err = s.Reprotect(ctx, symID, protectionGroupID, rDFGroup, pmaxClient, toLocal)
			if err != nil {
				return nil, err
			}
		case csiext.ActionTypes_SUSPEND.String():
			err := s.Suspend(ctx, symID, protectionGroupID, rDFGroup, pmaxClient)
			if err != nil {
				return nil, err
			}
		case csiext.ActionTypes_RESUME.String():
			err := s.Resume(ctx, symID, protectionGroupID, rDFGroup, pmaxClient)
			if err != nil {
				return nil, err
			}
		case csiext.ActionTypes_ESTABLISH.String():
			err := s.Establish(ctx, symID, protectionGroupID, rDFGroup, false, pmaxClient)
			if err != nil {
				return nil, err
			}
		default:
			return nil, status.Errorf(codes.Unknown, "The requested action does not match with supported actions")
		}
	} else {
		return nil, fmt.Errorf("%s is not a valid srdf mode for action execution", repMode)
	}
	var pgStatus *csiext.StorageProtectionGroupStatus
	if idempotent && psg != nil {
		pgStatus = getPGStatusFromSGRDFInfo(psg)
	} else {
		// Get the updated status
		pgStatus, err = s.getStorageProtectionGroupStatus(ctx, protectionGroupID, reqID, localParams)
		if err != nil {
			// Ignore the error for now, status should get updated in a future monitoring call
			csmlog.WithContext(ctx).Warnf("failed to get status for SG: %s, error: %s. continuing", protectionGroupID, err.Error())
		}
	}
	resp := &csiext.ExecuteActionResponse{
		Success: true,
		ActionTypes: &csiext.ExecuteActionResponse_Action{
			Action: req.GetAction(),
		},
		Status: pgStatus,
	}
	return resp, nil
}

func getActionString(actionType csiext.ActionTypes) (string, bool) {
	action := ""
	toLocal := false
	if strings.Contains(actionType.String(), "FAILOVER") {
		action = FailOver
	} else if strings.Contains(actionType.String(), "FAILBACK") {
		action = FailBack
	} else if strings.Contains(actionType.String(), "SWAP") {
		action = Swap
	} else if strings.Contains(actionType.String(), "REPROTECT") {
		action = Reprotect
	} else {
		action = actionType.String()
	}
	if strings.Contains(actionType.String(), "LOCAL") {
		toLocal = true
	}
	return action, toLocal
}

func (s *service) getStorageProtectionGroupStatus(ctx context.Context, protectionGroupID,
	reqID string, params map[string]string,
) (*csiext.StorageProtectionGroupStatus, error) {
	symID := params[path.Join(s.opts.ReplicationContextPrefix, SymmetrixIDParam)]
	pmaxClient, err := symmetrix.GetPowerMaxClient(symID)
	if err != nil {
		csmlog.WithContext(ctx).Error(err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}
	// log all parameters used in GetStorageProtectionGroupStatus call
	fields := map[string]interface{}{
		"RequestID":             reqID,
		"SymmetrixID":           symID,
		"ProtectedStorageGroup": protectionGroupID,
	}
	csmlog.WithFields(fields).Info("Executing GetStorageProtectionGroupStatus with following fields")
	_, rDFGno, repMode, err := GetRDFInfoFromSGID(protectionGroupID)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%s", err.Error())
	}
	if repMode == Async || repMode == Sync {
		psg, err := pmaxClient.GetStorageGroupRDFInfo(ctx, symID, protectionGroupID, rDFGno)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "Failed to Get RDF Info for protected SG (%s)", err.Error())
		}
		pgStatus := getPGStatusFromSGRDFInfo(psg)
		// Populate lag and bandwidth from SRDF group performance metrics.
		rdfGroupID, convErr := strconv.Atoi(rDFGno)
		if convErr == nil {
			endTime := time.Now().UnixMilli()
			startTime := endTime - FiveMinutes
			perfMetrics, perfErr := pmaxClient.GetRDFGroupMetrics(ctx, symID, rdfGroupID,
				[]string{"AvgCycleTime", "WriteMBs", "ReadMBs"}, startTime, endTime)
			if perfErr != nil {
				csmlog.WithContext(ctx).Warnf("Failed to get RDF group metrics for SG (%s), rdfGroup (%s): %s", protectionGroupID, rDFGno, perfErr.Error())
			} else if perfMetrics != nil && len(perfMetrics.ResultList.Result) > 0 {
				latest := perfMetrics.ResultList.Result[len(perfMetrics.ResultList.Result)-1]
				if latest.AvgCycleTime > 0 {
					pgStatus.LagSeconds = int64(latest.AvgCycleTime / 1000)
				}
				totalMBs := latest.WriteMBs + latest.ReadMBs
				if totalMBs > 0 {
					pgStatus.BandwidthBytesPerSec = int64(totalMBs * 1024 * 1024)
				}
			}
		}
		return pgStatus, nil
	}
	return nil, status.Errorf(codes.Internal, "expected error - invalid Replication mode")
}

func getPGStatusFromSGRDFInfo(psg *types.StorageGroupRDFG) *csiext.StorageProtectionGroupStatus {
	pgStatus := &csiext.StorageProtectionGroupStatus{}
	rdfState, isR1, mixedPersonalities, mixedStates := getStateAndSRDFPersonality(psg)
	if mixedPersonalities || mixedStates {
		csmlog.Infof("Mixed state (%v) or Mixed RDF personalities (%v) found", mixedStates, mixedPersonalities)
		pgStatus.State = csiext.StorageProtectionGroupStatus_UNKNOWN
		pgStatus.IsSource = false
	} else {
		pgStatus.IsSource = isR1
		switch rdfState {
		case Consistent, Synchronized:
			pgStatus.State = csiext.StorageProtectionGroupStatus_SYNCHRONIZED
		case SyncInProgress:
			pgStatus.State = csiext.StorageProtectionGroupStatus_SYNC_IN_PROGRESS
		case Suspended:
			pgStatus.State = csiext.StorageProtectionGroupStatus_SUSPENDED
		case FailedOver:
			pgStatus.State = csiext.StorageProtectionGroupStatus_FAILEDOVER
		default:
			csmlog.Infof("The status (%s) does not match with known actions", rdfState)
			pgStatus.State = csiext.StorageProtectionGroupStatus_UNKNOWN
		}
	}
	return pgStatus
}

func (s *service) GetStorageProtectionGroupStatus(ctx context.Context, req *csiext.GetStorageProtectionGroupStatusRequest) (*csiext.GetStorageProtectionGroupStatusResponse, error) {
	csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		csmlog.FieldOperation: "GetStorageProtectionGroupStatus",
		csmlog.FieldProtocol:  s.opts.TransportProtocol,
	}).Info("GetStorageProtectionGroupStatus called")

	var reqID string
	headers, ok := metadata.FromIncomingContext(ctx)
	if ok {
		if req, ok := headers["csi.requestid"]; ok && len(req) > 0 {
			reqID = req[0]
		}
	}
	protectionGroupID := req.GetProtectionGroupId()
	params := req.GetProtectionGroupAttributes()
	pgStatus, err := s.getStorageProtectionGroupStatus(ctx, protectionGroupID, reqID, params)
	if err != nil {
		return nil, err
	}
	csmlog.WithContext(ctx).Infof("The current state for SG (%s) is (%s).", protectionGroupID, pgStatus.State.String())
	resp := &csiext.GetStorageProtectionGroupStatusResponse{
		Status: pgStatus,
	}
	return resp, err
}

// getArrayIDFromTopologyRequirement returns the PowerMax ID based on
// topology requirements. Returns an empty string if no PowerMax ID is
// found or if all matching arrays are unavailable. Retained for backward
// compatibility with existing callers/tests that only need the array ID;
// callers that must surface the distinct all-arrays-unavailable error
// (AC-006) should use selectArrayFromTopologyRequirement instead.
func (s *service) getArrayIDFromTopologyRequirement(topologyRequirement *csi.TopologyRequirement) string {
	arrayID, _ := s.selectArrayFromTopologyRequirement(topologyRequirement)
	return arrayID
}

// selectArrayFromTopologyRequirement resolves topologyRequirement to a
// single PowerMax array ID. When the requirement matches multiple arrays
// sharing the same zone, it applies capacity-based selection instead of
// always picking the first candidate. Returns codes.InvalidArgument if no array matches the
// topology at all, or the distinct all-arrays-unavailable error (AC-006,
// codes.ResourceExhausted) if matching arrays exist but none are
// available.
func (s *service) selectArrayFromTopologyRequirement(topologyRequirement *csi.TopologyRequirement) (string, error) {
	noSuitableArrayErr := status.Errorf(codes.InvalidArgument, "A SYMID parameter is required")

	if topologyRequirement == nil || (len(topologyRequirement.GetRequisite()) == 0 && len(topologyRequirement.GetPreferred()) == 0) {
		csmlog.Warn("no topology requirements specified")
		return "", noSuitableArrayErr
	}

	if len(s.opts.StorageArrays) == 0 {
		csmlog.Warn("no storage arrays specified")
		return "", noSuitableArrayErr
	}

	// First try to get preferred requirements.
	candidates := s.checkTopologyRequirements(topologyRequirement.GetPreferred())

	// If there's no preferred requirements, try requisite requirements.
	if len(candidates) == 0 {
		csmlog.Warnf("No suitable arrays could be found from preffered accessibility requirements, checking requisite accessibility requirements")
		candidates = s.checkTopologyRequirements(topologyRequirement.GetRequisite())
		if len(candidates) == 0 {
			csmlog.Warnf("No suitable arrays could be found from requisite requirements: %v", topologyRequirement.GetRequisite())
			return "", noSuitableArrayErr
		}
	}

	// If using a SC without a systemID or topology section, K8s may give all topology labels on the nodes as accessibility requirements,
	// leaving it up to the driver to decide the array. When multiple arrays share the requested zone,
	// select the best candidate by capacity utilization rather than always picking the first in the list.
	if len(candidates) == 1 {
		csmlog.Infof("returning %s as ArrayID", candidates[0])
		return candidates[0], nil
	}

	zone := zoneFromTopologyRequirement(topologyRequirement)
	// selectArray emits the FR-3 §2.3.1 INFO/WARN/ERROR operational logs and
	// FR-3 selection-latency metric; avoid duplicate logging here.
	selected, err := s.selectArray(zone, candidates)
	if err != nil {
		return "", err
	}
	return selected, nil
}

// zoneFromTopologyRequirement extracts a human-readable zone identifier from
// a topology requirement for use in selection error messages. It prefers
// the "topology.kubernetes.io/zone" segment from the first preferred (or
// requisite) topology entry, falling back to "unknown" if not present.
func zoneFromTopologyRequirement(topologyRequirement *csi.TopologyRequirement) string {
	if topologyRequirement == nil {
		return ""
	}
	for _, topologies := range [][]*csi.Topology{topologyRequirement.GetPreferred(), topologyRequirement.GetRequisite()} {
		for _, topology := range topologies {
			if zone, ok := topology.GetSegments()["topology.kubernetes.io/zone"]; ok && zone != "" {
				return zone
			}
		}
	}
	return ""
}

func (s *service) checkTopologyRequirements(topologyRequirements []*csi.Topology) []string {
	candidates := make([]string, 0, 1)
	for _, topology := range topologyRequirements {
		for id, arrayConfig := range s.opts.StorageArrays {
			matchedLabels := 0
			if len(arrayConfig.Labels) == 0 {
				continue
			}

			for labelKey, labelValue := range arrayConfig.Labels {
				if segmentValue, ok := topology.Segments[labelKey]; ok && strings.EqualFold(segmentValue, labelValue.(string)) {
					matchedLabels++
				}
			}

			if matchedLabels == len(arrayConfig.Labels) {
				candidates = append(candidates, id)
			}
		}
	}
	if len(candidates) == 0 {
		csmlog.Infof("No suitable arrays could be found from requirements: %v", topologyRequirements)
	}

	// log.Infof("returning %s as ArrayID", candidates[0])
	return candidates
}

// getArrayIDFromTopology returns the PowerMax ID based on topology.
// Returns an empty string if no PowerMax ID is found or if all matching
// arrays are unavailable.
func (s *service) getArrayIDFromTopology(topology *csi.Topology) string {
	arrayID, _ := s.selectArrayFromTopology(topology)
	return arrayID
}

// selectArrayFromTopology is the single-topology counterpart of
// selectArrayFromTopologyRequirement, preserving the distinct
// all-arrays-unavailable error (AC-006) for callers (e.g. GetCapacity)
// that need to surface it rather than collapsing it to a generic
// "SYMID parameter is required" error.
func (s *service) selectArrayFromTopology(topology *csi.Topology) (string, error) {
	if topology == nil || len(topology.Segments) == 0 {
		csmlog.Warn("no topology specified")
		return "", status.Errorf(codes.InvalidArgument, "A SYMID parameter is required")
	}

	topologyRequirement := &csi.TopologyRequirement{
		Preferred: []*csi.Topology{
			topology,
		},
	}

	return s.selectArrayFromTopologyRequirement(topologyRequirement)
}

// resolveParameter will evaluate the parameter and return the
// value based on the priority of sources. The value from the
// params map is first chosen. If not found, the value from the
// array secret is used. If not found, the default value is used.
func (s *service) resolveParameter(params map[string]string, arrayID, param, defaultValue string) string {
	if len(params) > 0 {
		if result, ok := params[param]; ok {
			if len(result) == 0 {
				csmlog.Warnf("empty value for parameter '%s' for array '%s'", param, arrayID)
			}

			return result
		}
	}

	if len(arrayID) > 0 && len(s.opts.StorageArrays) > 0 {
		if array, ok := s.opts.StorageArrays[arrayID]; ok {
			for k, value := range array.Parameters {
				if strings.EqualFold(param, k) {
					return fmt.Sprintf("%v", value)
				}
			}
		}
	}

	return defaultValue
}

// getVersionCache returns the service's version cache, initializing it lazily if needed.
// Callers should not cache the returned pointer across calls.
func (s *service) getVersionCache() *versionCache {
	s.versionCacheOnce.Do(func() {
		if s.versionCache == nil {
			s.versionCache = newVersionCache()
		}
		s.versionCache.onRefresh = s.handleVersionRefresh
	})
	return s.versionCache
}

// isV4OrAbove checks if the PowerMax array is V4 or above by examining the microcode version.
// Take the first 2 digits of the microcode and convert to a number.
// If the number is greater than 59, the array is V4 or above.
func (s *service) isV4OrAbove(ctx context.Context, symID string, pmaxClient pmax.Pmax) bool {
	symmetrix, err := s.getVersionCache().getOrFetchSymmetrix(ctx, symID, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Warnf("Failed to get symmetrix info for %s: %s, defaulting to legacy clone", symID, err.Error())
		return false
	}
	microcode := symmetrix.Microcode
	if microcode == "" {
		csmlog.WithContext(ctx).Warnf("Microcode version is empty for array %s, defaulting to legacy clone", symID)
		return false
	}
	// Take the first 2 digits of the microcode and convert to number
	if len(microcode) < 2 {
		csmlog.WithContext(ctx).Warnf("Microcode version too short for array %s: %s, defaulting to legacy clone", symID, microcode)
		return false
	}
	modelNumberStr := microcode[:2]
	symmModelNumber, err := strconv.Atoi(modelNumberStr)
	if err != nil {
		csmlog.WithContext(ctx).Warnf("Failed to parse microcode version for array %s: %s, defaulting to legacy clone", symID, microcode)
		return false
	}
	csmlog.WithContext(ctx).Debugf("Array %s microcode: %s, model number prefix: %d", symID, microcode, symmModelNumber)

	if symmModelNumber > v4ModelThreshold {
		return true
	}
	return false
}

func (s *service) addZoneLabelsToVolumeAttributes(attributes map[string]string, arrayID string) {
	if array, ok := s.opts.StorageArrays[arrayID]; ok {
		for k, v := range array.Labels {
			attributes[k] = v.(string)
		}
	}
}

func (s *service) LinkSRDFCloneVolume(ctx context.Context, reqID string, symID string, srcVol, vol *types.Volume, localProtectionGroupID, localRDFGrpNo string, bias string, pmaxClient pmax.Pmax) error {
	// Guard rail: Validate input parameters
	if srcVol == nil {
		return status.Errorf(codes.InvalidArgument, "Source volume is nil")
	}
	if vol == nil {
		return status.Errorf(codes.InvalidArgument, "Target volume is nil")
	}
	if srcVol.VolumeID == "" {
		return status.Errorf(codes.InvalidArgument, "Source volume ID is empty")
	}
	if vol.VolumeID == "" {
		return status.Errorf(codes.InvalidArgument, "Target volume ID is empty")
	}

	// Take lock on SG
	var lockHandle string
	lockHandle = fmt.Sprintf("%s%s", localProtectionGroupID, symID)
	lockNum, err := requestLockFunc(lockHandle, reqID)
	if err != nil {
		return err
	}
	defer releaseLockFunc(lockHandle, reqID, lockNum)
	bbias, _ := strconv.ParseBool(bias)

	replicaRequest := types.ReplicationRequest{
		ReplicationPair: []types.ReplicationPair{
			{
				SourceVolumeName: srcVol.VolumeID,
				TargetVolumeName: vol.VolumeID,
			},
		},
		Establish:          true,
		EstablishTerminate: true,
	}
	// before cloning, we need to suspend the protected storage group
	err = suspend(ctx, symID, localProtectionGroupID, localRDFGrpNo, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("suspend failed for (%s) err: %s", localProtectionGroupID, err.Error())
		return status.Errorf(codes.Internal, "Failed to suspend clone volume (%s)", err.Error())
	}

	err = pmaxClient.CloneVolumeFromVolume(ctx, symID, replicaRequest)
	if err != nil {
		return status.Errorf(codes.Internal, "Failed to create SRDF volume from volume (%s)", err.Error())
	}

	// after cloning, we need to establish the protected storage group
	var parseErr error
	bbias, parseErr = strconv.ParseBool(bias)
	if parseErr != nil {
		csmlog.WithContext(ctx).Warnf("Invalid bias value '%s', defaulting to false", bias)
		bbias = false
	}

	err = establish(ctx, symID, localProtectionGroupID, localRDFGrpNo, bbias, pmaxClient)
	if err != nil {
		csmlog.WithContext(ctx).Errorf("establish failed for (%s) err: %s", localProtectionGroupID, err.Error())
		return status.Errorf(codes.Internal, "Failed to establish clone volume (%s)", err.Error())
	}
	return nil
}
