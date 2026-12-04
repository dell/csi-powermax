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

package proxy

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dell/csi-powermax/csireverseproxy/v2/pkg/cache"
	"github.com/dell/csi-powermax/csireverseproxy/v2/pkg/common"
	"github.com/dell/csi-powermax/csireverseproxy/v2/pkg/config"
	"github.com/dell/csi-powermax/csireverseproxy/v2/pkg/utils"
	"github.com/dell/csmlog"

	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/gorilla/mux"
)

const clientSymID = "proxyClientSymID"

// Proxy - represents a  Proxy
type Proxy struct {
	config        config.ProxyConfig
	requestID     uint64
	envoyMap      map[string]common.Envoy
	iteratorCache cache.Cache
	mutex         sync.Mutex
	authToken     string
}

// NewProxy - Given a proxy config, returns a proxy
func NewProxy(proxyConfig config.ProxyConfig) (*Proxy, error) {
	envoyMap := make(map[string]common.Envoy)
	for arrayID, serverArray := range proxyConfig.GetManagedArraysAndServers() {
		envoy := newEnvoyClient(serverArray)
		envoyMap[arrayID] = envoy
	}
	return &Proxy{
		config:        proxyConfig,
		envoyMap:      envoyMap,
		iteratorCache: cache.New("volume-iterators", 5*time.Minute),
	}, nil
}

func newEnvoyClient(serverArray config.StorageArrayServer) common.Envoy {
	primaryProxy := newReverseProxy(serverArray.PrimaryServer)
	envoy := common.NewEnvoy(&primaryProxy)
	envoy.SetPrimaryHTTPClient(newHTTPClient(serverArray.PrimaryServer))
	if serverArray.BackupServer != nil {
		backupProxy := newReverseProxy(*serverArray.BackupServer)
		backupHTTPClient := newHTTPClient(*serverArray.BackupServer)
		envoy.SetBackup(&backupProxy)
		envoy.SetBackupHTTPClient(backupHTTPClient)
	}
	return envoy
}

func newHTTPClient(mgmtServer config.ManagementServer) *http.Client {
	tlsConfig := newTLSConfig(mgmtServer)
	tr := &http.Transport{
		TLSClientConfig:     tlsConfig,
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 50,
	}
	client := &http.Client{Transport: tr}
	return client
}

func newReverseProxy(mgmtServer config.ManagementServer) common.Proxy {
	revProxy := httputil.NewSingleHostReverseProxy(&mgmtServer.Endpoint)
	revProxy.ModifyResponse = endpointIDModifyResponse(mgmtServer.Endpoint)
	tlsConfig := newTLSConfig(mgmtServer)
	revProxy.Transport = &http.Transport{
		TLSClientConfig:     tlsConfig,
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 50,
	}
	proxy := common.Proxy{
		ReverseProxy: revProxy,
		URL:          mgmtServer.Endpoint,
		Limits:       mgmtServer.Limits,
	}
	return proxy
}

func newTLSConfig(mgmtServer config.ManagementServer) *tls.Config {
	tlsConfig := tls.Config{
		InsecureSkipVerify: mgmtServer.SkipCertificateValidation, // #nosec G402 InsecureSkipVerify cannot be false always as expected by gosec, this needs to be configurable
	}
	if !mgmtServer.SkipCertificateValidation {
		caCert, err := os.ReadFile(mgmtServer.CertFile)
		if err != nil {
			csmlog.Fatalf("%v", err)
		}
		caCertPool := x509.NewCertPool()
		caCertPool.AppendCertsFromPEM(caCert)
		tlsConfig.RootCAs = caCertPool
	}
	return &tlsConfig
}

func (revProxy *Proxy) setEnvoy(arrayID string, envoy common.Envoy) {
	revProxy.mutex.Lock()
	defer revProxy.mutex.Unlock()
	revProxy.envoyMap[arrayID] = envoy
}

func (revProxy *Proxy) removeEnvoy(arrayID string) {
	revProxy.mutex.Lock()
	defer revProxy.mutex.Unlock()
	delete(revProxy.envoyMap, arrayID)
}

func (revProxy *Proxy) getHTTPClient(symID string) (*http.Client, error) {
	revProxy.mutex.Lock()
	defer revProxy.mutex.Unlock()
	if envoy, ok := revProxy.envoyMap[symID]; ok {
		return envoy.GetActiveHTTPClient(), nil
	}
	return nil, fmt.Errorf("no http client found for the given symid")
}

func (revProxy *Proxy) getProxyByURL(symmURL common.SymmURL) (common.Proxy, error) {
	revProxy.mutex.Lock()
	defer revProxy.mutex.Unlock()
	proxy := common.Proxy{}
	if envoy, ok := revProxy.envoyMap[symmURL.SymmetrixID]; ok {
		if envoy.GetPrimary().URL == symmURL.URL {
			return *envoy.GetPrimary(), nil
		} else if envoy.GetBackup().URL == symmURL.URL {
			return *envoy.GetBackup(), nil
		}
	}
	return proxy, fmt.Errorf("no proxy found for this URL")
}

func (revProxy *Proxy) getProxyBySymmID(storageArrayID string) (common.Proxy, error) {
	revProxy.mutex.Lock()
	defer revProxy.mutex.Unlock()
	proxy := common.Proxy{}
	storageArrays := revProxy.config.GetStorageArray(storageArrayID)
	if len(storageArrays) != 0 {
		if envoy, ok := revProxy.envoyMap[storageArrayID]; ok {
			return *envoy.GetActiveProxy(), nil
		}
		return proxy, fmt.Errorf("failed to find reverseproxy for the array id")
	}
	return proxy, fmt.Errorf("failed to find array id in the configuration")
}

func (revProxy *Proxy) getAuthorisedArrays(res http.ResponseWriter, req *http.Request) ([]string, error) {
	// In secret mode, validate Basic Auth against any management server's
	// credentials, then return all managed arrays. This avoids the
	// proxyCredentials map which is keyed by username only and silently
	// drops arrays when the same username has different passwords.
	if os.Getenv(common.EnvReverseProxyUseSecret) == "true" {
		if err := revProxy.authenticateSecretMode(res, req); err != nil {
			return nil, err
		}
		allArrays := revProxy.config.GetStorageArray("")
		ids := make([]string, 0, len(allArrays))
		for _, a := range allArrays {
			ids = append(ids, a.StorageArrayIdentifier)
		}
		if len(ids) == 0 {
			utils.WriteHTTPError(res, "no managed arrays configured", utils.StatusUnAuthorized)
			return nil, fmt.Errorf("no managed arrays configured")
		}
		csmlog.Infof("Authorized arrays (secret mode) - %s", ids)
		return ids, nil
	}
	// ConfigMap mode: existing behavior
	username, password, ok := req.BasicAuth()
	if !ok {
		utils.WriteHTTPError(res, "no authorization provided", utils.StatusUnAuthorized)
		return nil, fmt.Errorf("no authorization provided")
	}
	symIDs := revProxy.config.GetAuthorizedArrays(username, password)
	if len(symIDs) == 0 {
		utils.WriteHTTPError(res, "No managed arrays under this user", utils.StatusUnAuthorized)
		return nil, fmt.Errorf("no managed arrays under this user")
	}
	csmlog.Infof("Authorized arrays - %s", symIDs)
	return symIDs, nil
}

func (revProxy *Proxy) getRequestID() string {
	revProxy.mutex.Lock()
	defer revProxy.mutex.Unlock()
	requestID := fmt.Sprintf("%d", atomic.AddUint64(&revProxy.requestID, 1))
	return requestID
}

func (revProxy *Proxy) getIteratorByID(iterID string) (common.SymmURL, error) {
	u4p := common.SymmURL{}
	if u4p, ok := revProxy.iteratorCache.Get(iterID); ok {
		return u4p.(common.SymmURL), nil
	}
	return u4p, fmt.Errorf("no symm info found for this iterator")
}

func (revProxy *Proxy) setIteratorID(resp *http.Response, URL url.URL, symID string) (*types.VolumeIterator, error) {
	volumeIterator := &types.VolumeIterator{}
	decoder := json.NewDecoder(resp.Body)
	if err := decoder.Decode(volumeIterator); err != nil {
		return nil, err
	}
	revProxy.iteratorCache.Set(volumeIterator.ID, common.SymmURL{
		SymmetrixID: symID,
		URL:         URL,
	})
	csmlog.Debugf("Added Iterator (%s)", volumeIterator.ID)
	return volumeIterator, nil
}

func (revProxy *Proxy) setVolumeListID(resp *http.Response, URL url.URL, symID string) (*types.Volumev1, error) {
	csmlog.Debugf("Decoding Volumev1 response for Symmetrix ID: %s, URL: %v", symID, URL)
	volumev1 := &types.Volumev1{}
	decoder := json.NewDecoder(resp.Body)
	if err := decoder.Decode(volumev1); err != nil {
		csmlog.Errorf("Failed to decode Volumev1 response: %v", err)
		return nil, err
	}
	csmlog.Debugf("Successfully decoded Volumev1 response for Symmetrix ID: %s, URL: %v", symID, URL)

	csmlog.Debugf("Setting iterator cache for %d volumes", len(volumev1.Volumes))
	for _, vol := range volumev1.Volumes {
		csmlog.Debugf("Setting iterator cache for volume ID: %s, Symmetrix ID: %s, URL: %v", vol.ID, symID, URL)
		revProxy.iteratorCache.Set(vol.ID, common.SymmURL{
			SymmetrixID: symID,
			URL:         URL,
		})
		csmlog.Debugf("Added Volume (%s) to iterator cache", vol.ID)
	}
	csmlog.Debugf("Successfully set iterator cache for Symmetrix ID: %s, URL: %v", symID, URL)
	return volumev1, nil
}

func (revProxy *Proxy) setPortGroups(resp *http.Response, URL url.URL, symID string) (*types.PortGroupListResult, error) {
	csmlog.Debugf("Decoding PortGroupListResult: %s, URL: %v", symID, URL)

	portGroups := &types.PortGroupListResult{}
	decoder := json.NewDecoder(resp.Body)
	if err := decoder.Decode(portGroups); err != nil {
		csmlog.Errorf("Failed to decode port groups response: %v", err)
		return nil, err
	}
	for _, pg := range portGroups.Results {
		csmlog.Debugf("Port Group ID: %s", pg.ID)
		for _, port := range pg.Ports {
			csmlog.Debugf("  Port ID: %s, Type: %s, Director ID: %s", port.PortID, port.Type, port.Director.ID)
		}
	}
	csmlog.Debugf("Successfully decoded port groups: %s", symID)
	return portGroups, nil
}

// SetAuthToken sets the shared authentication token used to validate inbound requests.
// When set, every request must include the matching token in the X-Proxy-Auth-Token header.
func (revProxy *Proxy) SetAuthToken(token string) {
	revProxy.mutex.Lock()
	defer revProxy.mutex.Unlock()
	revProxy.authToken = token
}

func (revProxy *Proxy) tokenAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		revProxy.mutex.Lock()
		token := revProxy.authToken
		revProxy.mutex.Unlock()
		if token != "" {
			provided := r.Header.Get(common.ProxyAuthTokenHeader)
			if provided == "" {
				utils.WriteHTTPError(w, "missing proxy auth token", utils.StatusUnAuthorized)
				return
			}
			if provided != token {
				utils.WriteHTTPError(w, "invalid proxy auth token", utils.StatusUnAuthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (revProxy *Proxy) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := revProxy.getRequestID()
		r.URL.Path = strings.TrimSuffix(r.URL.Path, "/")
		r.Header.Set("RequestID", reqID)
		logMsg := fmt.Sprintf("Request ID: %s - %s %s", reqID, r.Method, r.URL)
		csmlog.Info(logMsg)
		next.ServeHTTP(w, r)
	})
}

func (revProxy *Proxy) getResponseIfAuthorised(res http.ResponseWriter, req *http.Request, symID string) (*http.Response, error) {
	proxy, err := revProxy.getProxyBySymmID(symID)
	if err != nil {
		http.Error(res, err.Error(), 500)
		return nil, err
	}
	client, err := revProxy.getHTTPClient(symID)
	if err != nil {
		http.Error(res, err.Error(), 500)
		return nil, err
	}
	path := proxy.URL.String() + req.URL.Path
	if req.URL.RawQuery != "" {
		path = path + "?" + req.URL.RawQuery
	}

	requestID := req.Header.Get("RequestID")

	// Validate backend URL scheme before making request to prevent SSRF
	// Wrong: req.URL.Scheme (incoming request URL - always empty for relative paths)
	// Correct: proxy.URL.Scheme (backend URL that actually needs validation)
	if proxy.URL.Scheme != "http" && proxy.URL.Scheme != "https" {
		utils.WriteHTTPError(res, "unsupported URL scheme: "+proxy.URL.Scheme, utils.StatusInternalError)
		return nil, fmt.Errorf("unsupported URL scheme: %s", proxy.URL.Scheme)
	}
	req, err = http.NewRequest(req.Method, path, req.Body) // #nosec G704 - URL scheme validation implemented above
	if err != nil {
		http.Error(res, err.Error(), 500)
		return nil, err
	}

	req.Header.Set("RequestID", requestID)
	revProxy.modifyHTTPRequest(res, req, proxy.URL)
	lockID := proxy.URL.String()
	restCall := fmt.Sprintf("%s %s", req.Method, req.URL)
	lockType := utils.GetRequestType(req)
	defer utils.Elapsed(requestID, restCall)()
	lock := utils.Lock{
		ID:             lockID,
		RequestID:      requestID,
		LockType:       lockType,
		MaxOutStanding: utils.GetMaxOutStanding(lockType, proxy.Limits),
		MaxActive:      utils.GetMaxActive(lockType, proxy.Limits),
	}
	err = lock.Lock()
	if err != nil {
		csmlog.Error("server busy")
		utils.WriteHTTPError(res, "server busy", utils.StatusProxyBusy)
		return nil, err
	}
	defer lock.Release()

	// Validate URL scheme before making request to prevent SSRF
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		utils.WriteHTTPError(res, "unsupported URL scheme: "+req.URL.Scheme, utils.StatusInternalError)
		return nil, fmt.Errorf("unsupported URL scheme: %s", req.URL.Scheme)
	}
	return client.Do(req) // #nosec G704 - URL scheme validation implemented above
}

func (revProxy *Proxy) modifyHTTPRequest(res http.ResponseWriter, req *http.Request, targetURL url.URL) {
	req.Header.Set("X-Forwarded-Host", req.Header.Get("Host"))
	creds, err := revProxy.config.GetManagementServerCredentials(targetURL)
	if err != nil {
		utils.WriteHTTPError(res, err.Error(), utils.StatusUnAuthorized)
	}
	req.Header.Set("Authorization", utils.BasicAuth(creds))
	req.Host = targetURL.Host
}

func (revProxy *Proxy) updateEnvoy(arrayID, proxyType string, server config.ManagementServer) {
	revProxy.mutex.Lock()
	defer revProxy.mutex.Unlock()
	if envoy, ok := revProxy.envoyMap[arrayID]; ok {
		if proxyType == "PRIMARY" {
			proxy := newReverseProxy(server)
			envoy.SetPrimary(&proxy)
			envoy.SetPrimaryHTTPClient(newHTTPClient(server))
		} else if proxyType == "BACKUP" {
			proxy := newReverseProxy(server)
			envoy.SetBackup(&proxy)
			envoy.SetBackupHTTPClient(newHTTPClient(server))
		}
	}
}

func (revProxy *Proxy) setBackupEnvoy(arrayID string, server config.ManagementServer) {
	revProxy.mutex.Lock()
	defer revProxy.mutex.Unlock()
	if envoy, ok := revProxy.envoyMap[arrayID]; ok {
		proxy := newReverseProxy(server)
		envoy.SetBackup(&proxy)
		envoy.SetBackupHTTPClient(newHTTPClient(server))
	}
}

func (revProxy *Proxy) removeBackupEnvoy(arrayID string) {
	revProxy.mutex.Lock()
	defer revProxy.mutex.Unlock()
	if envoy, ok := revProxy.envoyMap[arrayID]; ok {
		envoy.RemoveBackupProxy()
		envoy.RemoveBackupHTTPClient()
	}
}

func (revProxy *Proxy) hasServerChanged(oldServer, newServer config.ManagementServer) bool {
	return oldServer.Endpoint != newServer.Endpoint ||
		oldServer.CertFile != newServer.CertFile ||
		oldServer.CredentialSecret != newServer.CredentialSecret ||
		oldServer.Limits != newServer.Limits ||
		oldServer.SkipCertificateValidation != newServer.SkipCertificateValidation ||
		oldServer.Username != newServer.Username ||
		oldServer.Password != newServer.Password
}

// UpdateConfig - Given a new proxy config, updates the Proxy
func (revProxy *Proxy) UpdateConfig(proxyConfig config.ProxyConfig) error {
	if reflect.DeepEqual(revProxy.config, proxyConfig) {
		csmlog.Info("No changes detected in the configuration")
		return nil
	}

	csmlog.Info("Updating proxy config since changes detected in the configuration")
	oldServerArrayMap := revProxy.config.GetManagedArraysAndServers()
	serverArrayMap := proxyConfig.GetManagedArraysAndServers()

	// Update/Add envoy clients
	for arrayID, serverArray := range serverArrayMap {
		if oldServerArray, ok := oldServerArrayMap[arrayID]; ok {
			if revProxy.hasServerChanged(oldServerArray.PrimaryServer, serverArray.PrimaryServer) {
				revProxy.updateEnvoy(arrayID, "PRIMARY", serverArray.PrimaryServer)
			}
			if serverArray.BackupServer == nil && oldServerArray.BackupServer != nil {
				revProxy.removeBackupEnvoy(arrayID)
			} else if serverArray.BackupServer != nil && oldServerArray.BackupServer == nil {
				revProxy.setBackupEnvoy(arrayID, *serverArray.BackupServer)
			} else if serverArray.BackupServer != nil && oldServerArray.BackupServer != nil && revProxy.hasServerChanged(*oldServerArray.BackupServer, *serverArray.BackupServer) {
				revProxy.updateEnvoy(arrayID, "BACKUP", *serverArray.BackupServer)
			}
		} else {
			envoy := newEnvoyClient(serverArray)
			revProxy.setEnvoy(arrayID, envoy)
		}
	}

	// Delete envoy clients
	for arrayID := range oldServerArrayMap {
		if _, ok := serverArrayMap[arrayID]; !ok {
			revProxy.removeEnvoy(arrayID)
		}
	}

	revProxy.updateConfig(proxyConfig)
	if reflect.DeepEqual(revProxy.config, proxyConfig) {
		csmlog.Info("Changes applied successfully")
	}
	return nil
}

func (revProxy *Proxy) updateConfig(proxyConfig config.ProxyConfig) {
	revProxy.mutex.Lock()
	defer revProxy.mutex.Unlock()
	revProxy.config = proxyConfig
}

// GetRouter - setups the http handlers and returns a http handler
func (revProxy *Proxy) GetRouter() http.Handler {
	router := mux.NewRouter()
	router.Use(revProxy.symIDMiddleware)
	router.Path(utils.PrefixV1+"/systems/{symid}/volumes").Queries("limit", "{limit}").HandlerFunc(revProxy.ServeReverseProxy)
	router.Path(utils.PrefixV1 + "/systems/{symid}/volumes").HandlerFunc(revProxy.GetVolumes)
	router.Path(utils.PrefixV1 + "/systems/{symid}/port-groups").HandlerFunc(revProxy.GetPortGroups)
	router.Path(utils.PrefixV1 + "/systems/{symid}/storage-groups").HandlerFunc(revProxy.ServeReverseProxy)
	router.Path(utils.Prefix + "/{version}/sloprovisioning/symmetrix/{symid}/volume").HandlerFunc(revProxy.ServeVolume)
	router.PathPrefix(utils.Prefix + "/{version}/sloprovisioning/symmetrix/{symid}").HandlerFunc(revProxy.ServeReverseProxy)
	router.PathPrefix(utils.Prefix + "/{version}/system/symmetrix/{symid}").HandlerFunc(revProxy.ServeReverseProxy)
	router.PathPrefix(utils.Prefix + "/{version}/sloprovisioning/symmetrix/{symid}").HandlerFunc(revProxy.ServeReverseProxy)
	router.PathPrefix(utils.PrivatePrefix + "/{version}/replication/symmetrix/{symid}").HandlerFunc(revProxy.ServeReverseProxy)
	router.PathPrefix(utils.PrivatePrefix + "/{version}/sloprovisioning/symmetrix/{symid}").HandlerFunc(revProxy.ServeReverseProxy)
	router.PathPrefix(utils.PrivateV1Prefix + "/systems/{symid}").HandlerFunc(revProxy.ServeReverseProxy)
	router.PathPrefix(utils.Prefix + "/{version}/replication/symmetrix/{symid}").HandlerFunc(revProxy.ServeReverseProxy)

	// endpoints without symmetrix id
	router.HandleFunc(utils.Prefix+"/{version}/sloprovisioning/symmetrix", revProxy.ifNoSymIDInvoke(revProxy.ServeSymmetrix))
	router.HandleFunc(utils.Prefix+"/common/Iterator/{iterId}/page", revProxy.ServeIterator)
	router.HandleFunc(utils.Prefix+"/{version}/system/symmetrix", revProxy.ifNoSymIDInvoke(revProxy.ServeSymmetrix))
	router.HandleFunc(utils.Prefix+"/{version}/system/version", revProxy.ifNoSymIDInvoke(revProxy.ServeVersions))
	router.HandleFunc(utils.Prefix+"/version", revProxy.ifNoSymIDInvoke(revProxy.ServeVersions))
	// performance
	router.HandleFunc(utils.Prefix+"/performance/Array/keys", revProxy.ifNoSymIDInvoke(revProxy.ServePerformance))
	router.HandleFunc(utils.Prefix+"/performance/Volume/metrics", revProxy.ifNoSymIDInvoke(revProxy.ServeVolumePerformance))
	router.HandleFunc(utils.Prefix+"/performance/file/filesystem/metrics", revProxy.ifNoSymIDInvoke(revProxy.ServeFSPerformance))

	// Snapshot
	router.HandleFunc(utils.Prefix+"/{version}/replication/capabilities/symmetrix", revProxy.ifNoSymIDInvoke(revProxy.ServeReplicationCapabilities))

	// file
	router.PathPrefix(utils.InternalPrefix + "/{version}/file/symmetrix/{symid}").HandlerFunc(revProxy.ServeReverseProxy)
	router.PathPrefix(utils.Prefix + "/{version}/file/symmetrix/{symid}").HandlerFunc(revProxy.ServeReverseProxy)

	// migration
	router.PathPrefix(utils.Prefix + "/{version}/migration/symmetrix/{symid}").HandlerFunc(revProxy.ServeReverseProxy)

	csmlog.Info("started print path")
	err := router.Walk(func(route *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		pathTemplate, err := route.GetPathTemplate()
		if err != nil {
			pathTemplate = "<unknown>"
		}

		methods, err := route.GetMethods()
		if err != nil {
			methods = []string{"ANY"}
		}

		csmlog.Infof("Registered Route: %s Methods: %v", pathTemplate, methods)

		return nil
	})
	if err != nil {
		csmlog.Errorf("Error walking routes: %v", err)
	}

	return revProxy.tokenAuthMiddleware(revProxy.loggingMiddleware(router))
}

func (revProxy *Proxy) ifNoSymIDInvoke(customHandler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if symid, ok := revProxy.getSymID(r); ok {
			csmlog.Debugf("Invoking revproxy client for %s.", symid)
			revProxy.ServeReverseProxy(w, r)
		} else {
			csmlog.Debug("Invoking the common handler.")
			customHandler(w, r)
		}
	}
}

func (revProxy *Proxy) symIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vars := mux.Vars(r)
		if symid := r.Header.Get("symid"); symid != "" {
			// A header must not override the array selected by the URL path.
			if pathSymID, ok := vars["symid"]; !ok || pathSymID == symid {
				vars[clientSymID] = symid
				mux.SetURLVars(r, vars)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// authenticateSecretMode validates the request's Basic Auth against the
// configured management server credentials, writing a 401 on failure.
func (revProxy *Proxy) authenticateSecretMode(res http.ResponseWriter, req *http.Request) error {
	username, password, ok := req.BasicAuth()
	if !ok {
		utils.WriteHTTPError(res, "no authorization provided", utils.StatusUnAuthorized)
		return fmt.Errorf("no authorization provided")
	}
	if !revProxy.config.IsCredentialValidForAnyServer(username, password) {
		utils.WriteHTTPError(res, "invalid credentials", utils.StatusUnAuthorized)
		return fmt.Errorf("invalid credentials")
	}
	return nil
}

func (revProxy *Proxy) isAuthorized(res http.ResponseWriter, req *http.Request, storageArrayID string) error {
	// In secret mode the proxyCredentials map is keyed by username only, so
	// the same username with different passwords across Unisphere instances
	// silently drops arrays. Instead, validate Basic Auth against any
	// configured management server's credentials, then verify the array
	// exists. This keeps authentication while supporting per-Unisphere
	// passwords.
	if os.Getenv(common.EnvReverseProxyUseSecret) == "true" {
		if err := revProxy.authenticateSecretMode(res, req); err != nil {
			return err
		}
		arrays := revProxy.config.GetStorageArray(storageArrayID)
		if len(arrays) == 0 {
			utils.WriteHTTPError(res, "unknown storage array", utils.StatusUnAuthorized)
			return fmt.Errorf("unknown storage array: %s", storageArrayID)
		}
		return nil
	}
	// ConfigMap mode: existing behavior
	username, password, ok := req.BasicAuth()
	if !ok {
		utils.WriteHTTPError(res, "no authorization provided", utils.StatusUnAuthorized)
	}
	_, err := revProxy.config.IsUserAuthorized(username, password, storageArrayID)
	if err != nil {
		utils.WriteHTTPError(res, err.Error(), utils.StatusUnAuthorized)
	}
	return err
}

func (revProxy *Proxy) modifyRequest(res http.ResponseWriter, req *http.Request, targetURL url.URL) {
	// Update the headers to allow for SSL redirection
	req.URL.Host = targetURL.Host
	req.URL.Scheme = targetURL.Scheme
	req.Header.Set("X-Forwarded-Host", req.Header.Get("Host"))
	creds, err := revProxy.config.GetManagementServerCredentials(targetURL)
	if err != nil {
		utils.WriteHTTPError(res, err.Error(), utils.StatusUnAuthorized)
		return
	}
	req.Header.Set("Authorization", utils.BasicAuth(creds))
	req.Host = targetURL.Host
}

func (revProxy *Proxy) getSymID(req *http.Request) (string, bool) {
	return symIDFromRequest(req)
}

// ServeReverseProxy - serves a reverse proxy request
func (revProxy *Proxy) ServeReverseProxy(res http.ResponseWriter, req *http.Request) {
	symID, ok := revProxy.getSymID(req)
	if !ok {
		http.Error(res, "symmetrix id missing", 400)
		return
	}
	err := revProxy.isAuthorized(res, req, symID)
	if err != nil {
		return
	}
	proxy, err := revProxy.getProxyBySymmID(symID)
	if err != nil {
		http.Error(res, err.Error(), 500)
	} else {
		revProxy.modifyRequest(res, req, proxy.URL)
		lockID := proxy.URL.String()
		requestID := req.Header.Get("RequestID")
		lockType := utils.GetRequestType(req)
		defer utils.Elapsed(requestID, "Total")()
		lock := utils.Lock{
			ID:             lockID,
			RequestID:      requestID,
			LockType:       lockType,
			MaxOutStanding: utils.GetMaxOutStanding(lockType, proxy.Limits),
			MaxActive:      utils.GetMaxActive(lockType, proxy.Limits),
		}
		err := lock.Lock()
		if err != nil {
			utils.WriteHTTPError(res, "server busy", utils.StatusProxyBusy)
			return
		}
		defer utils.Elapsed(requestID, "Unisphere RESTAPI response")()
		defer lock.Release()
		// Validate URL scheme before making request to prevent SSRF
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			utils.WriteHTTPError(res, "unsupported URL scheme: "+req.URL.Scheme, utils.StatusInternalError)
			return
		}
		proxy.ReverseProxy.ServeHTTP(res, req) // #nosec G704 - URL scheme validation implemented above
	}
}

// ServeVersions - handler function for the version endpoint
func (revProxy *Proxy) ServeVersions(res http.ResponseWriter, req *http.Request) {
	symIDs, err := revProxy.getAuthorisedArrays(res, req)
	if err != nil {
		return
	}
	for _, symID := range symIDs {
		resp, err := revProxy.getResponseIfAuthorised(res, req, symID)
		if err != nil {
			csmlog.Errorf("Authorisation step fails for: (%s) symID with error (%s)", symID, err.Error())
			continue
		}
		if resp != nil {
			defer resp.Body.Close()
			err = utils.IsValidResponse(resp)
			if err != nil {
				csmlog.Errorf("Get version step fails for: (%s) symID with error (%s)", symID, err.Error())
				utils.WriteHTTPError(res, err.Error(), resp.StatusCode)
			} else {
				versionDetails := new(types.VersionDetails)
				if err := json.NewDecoder(resp.Body).Decode(versionDetails); err != nil {
					utils.WriteHTTPError(res, "decoding error: "+err.Error(), 400)
					csmlog.Errorf("decoding error: %s", err.Error())
				} else {
					utils.WriteHTTPResponse(res, versionDetails)
				}
			}
			return
		}
	}
}

// ServePerformance - handler function for the performance endpoint
func (revProxy *Proxy) ServePerformance(res http.ResponseWriter, req *http.Request) {
	symIDs, err := revProxy.getAuthorisedArrays(res, req)
	if err != nil {
		return
	}
	for _, symID := range symIDs {
		_, err := revProxy.getResponseIfAuthorised(res, req, symID)
		if err != nil {
			csmlog.Errorf("Authorisation step fails for: (%s) symID with error (%s)", symID, err.Error())
		}
	}
}

// ServeVolumePerformance - handler function for the performance endpoint
func (revProxy *Proxy) ServeVolumePerformance(res http.ResponseWriter, req *http.Request) {
	reqParam := new(types.VolumeMetricsParam)
	decoder := json.NewDecoder(req.Body)
	if err := decoder.Decode(reqParam); err != nil {
		csmlog.Errorf("Decoding fails for metrics req for volume: %s", err.Error())
		utils.WriteHTTPError(res, "failed to decode request", http.StatusInternalServerError)
		return
	}
	if err := revProxy.isAuthorized(res, req, reqParam.SystemID); err != nil {
		return
	}

	resp, err := revProxy.getResponseIfAuthorised(res, req, reqParam.SystemID)
	if err != nil {
		// error response written as part of call to getResponseIfAuthorised
		csmlog.Errorf("Authorization step fails for: (%s) symID with error (%s)", reqParam.SystemID, err.Error())
		return
	}

	defer resp.Body.Close()
	err = utils.IsValidResponse(resp)
	if err != nil {
		csmlog.Errorf("Get performance metrics step fails for: (%s) symID with error (%s)", reqParam.SystemID, err.Error())
		utils.WriteHTTPError(res, err.Error(), resp.StatusCode)
	} else {
		metricsIterator := new(types.VolumeMetricsIterator)
		if err := json.NewDecoder(resp.Body).Decode(metricsIterator); err != nil {
			utils.WriteHTTPError(res, "decoding error: "+err.Error(), 400)
			csmlog.Errorf("decoding error: %s", err.Error())
		}
		utils.WriteHTTPResponse(res, metricsIterator)
	}
}

// ServeFSPerformance - handler function for the performance endpoint
func (revProxy *Proxy) ServeFSPerformance(res http.ResponseWriter, req *http.Request) {
	reqParam := new(types.FileSystemMetricsParam)
	decoder := json.NewDecoder(req.Body)
	if err := decoder.Decode(reqParam); err != nil {
		csmlog.Errorf("Decoding fails for metrics req for volume: %s", err.Error())
		utils.WriteHTTPError(res, "failed to decode request", http.StatusInternalServerError)
		return
	}
	if err := revProxy.isAuthorized(res, req, reqParam.SystemID); err != nil {
		return
	}

	resp, err := revProxy.getResponseIfAuthorised(res, req, reqParam.SystemID)
	if err != nil {
		// error response written as part of call to getResponseIfAuthorised
		csmlog.Errorf("Authorization step fails for: (%s) symID with error (%s)", reqParam.SystemID, err.Error())
		return
	}

	defer resp.Body.Close()
	err = utils.IsValidResponse(resp)
	if err != nil {
		csmlog.Errorf("Get performance metrics step fails for: (%s) symID with error (%s)", reqParam.SystemID, err.Error())
		utils.WriteHTTPError(res, err.Error(), resp.StatusCode)
	} else {
		metricsIterator := new(types.FileSystemMetricsIterator)
		if err := json.NewDecoder(resp.Body).Decode(metricsIterator); err != nil {
			utils.WriteHTTPError(res, "decoding error: "+err.Error(), 400)
			csmlog.Errorf("decoding error: %s", err.Error())
		}
		utils.WriteHTTPResponse(res, metricsIterator)
	}
}

// ServeIterator - handler function for volume iterator endpoint
func (revProxy *Proxy) ServeIterator(res http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	iterID := vars["iterId"]
	u4p, err := revProxy.getIteratorByID(iterID)
	if err != nil {
		utils.WriteHTTPError(res, "Missing Iterator info", utils.StatusInternalError)
		return
	}
	err = revProxy.isAuthorized(res, req, u4p.SymmetrixID)
	if err != nil {
		return
	}
	proxy, err := revProxy.getProxyByURL(u4p)
	if err != nil {
		utils.WriteHTTPError(res, "No Proxy found", utils.StatusInternalError)
		return
	}
	revProxy.modifyRequest(res, req, u4p.URL)
	lockID := u4p.URL.String()
	requestID := req.Header.Get("RequestID")
	restCall := fmt.Sprintf("%s %s", req.Method, req.URL)
	lockType := utils.GetRequestType(req)
	defer utils.Elapsed(requestID, restCall)()
	lock := utils.Lock{
		ID:             lockID,
		RequestID:      requestID,
		LockType:       lockType,
		MaxOutStanding: utils.GetMaxOutStanding(lockType, proxy.Limits),
		MaxActive:      utils.GetMaxActive(lockType, proxy.Limits),
	}
	err = lock.Lock()
	if err != nil {
		utils.WriteHTTPError(res, "failed to obtain lock", utils.StatusInternalError)
	}
	defer lock.Release()
	// Validate URL scheme before making request to prevent SSRF
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		utils.WriteHTTPError(res, "unsupported URL scheme: "+req.URL.Scheme, utils.StatusInternalError)
		return
	}
	proxy.ReverseProxy.ServeHTTP(res, req) // #nosec G704 - URL scheme validation implemented above
}

// ServeSymmetrix - handler function for symmetrix list endpoint
func (revProxy *Proxy) ServeSymmetrix(res http.ResponseWriter, req *http.Request) {
	symIDs, err := revProxy.getAuthorisedArrays(res, req)
	if err != nil {
		return
	}
	allSymmetrixIDList := new(types.SymmetrixIDList)

	for _, symID := range symIDs {
		func() {
			resp, err := revProxy.getResponseIfAuthorised(res, req, symID)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			err = utils.IsValidResponse(resp)
			if err != nil {
				csmlog.Errorf("Get Symmetrix step fails for: (%s) symID with error (%s)", symID, err.Error())
			} else {
				symmetrixList := new(types.SymmetrixIDList)
				if err := json.NewDecoder(resp.Body).Decode(symmetrixList); err != nil {
					utils.WriteHTTPError(res, "decoding error: "+err.Error(), 400)
					csmlog.Errorf("decoding error: %s", err.Error())
				}

				allSymmetrixIDList.SymmetrixIDs = append(allSymmetrixIDList.SymmetrixIDs, symmetrixList.SymmetrixIDs...)
			}
		}()
	}
	if len(allSymmetrixIDList.SymmetrixIDs) == 0 {
		// No valid response found, return Not Found
		utils.WriteHTTPError(res, "No valid response from the unisphere", utils.StatusNotFound)
	} else {
		utils.WriteHTTPResponse(res, allSymmetrixIDList)
	}
}

// ServeReplicationCapabilities - handler function for replicationcapabilities endpoint
func (revProxy *Proxy) ServeReplicationCapabilities(res http.ResponseWriter, req *http.Request) {
	symIDs, err := revProxy.getAuthorisedArrays(res, req)
	if err != nil {
		return
	}
	symRepCapabilities := new(types.SymReplicationCapabilities)
	for _, symID := range symIDs {
		func() {
			resp, err := revProxy.getResponseIfAuthorised(res, req, symID)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			err = utils.IsValidResponse(resp)
			if err != nil {
				csmlog.Errorf("Get replication capabilities step fails for: (%s) symID with error (%s)", symID, err.Error())
			} else {
				symCapabilities := new(types.SymReplicationCapabilities)
				if err := json.NewDecoder(resp.Body).Decode(symCapabilities); err != nil {
					utils.WriteHTTPError(res, "decoding error: "+err.Error(), 400)
					csmlog.Errorf("decoding error: %s", err.Error())
				}

				symRepCapabilities.SymmetrixCapability = append(symRepCapabilities.SymmetrixCapability, symCapabilities.SymmetrixCapability...)
			}
		}()
	}
	if len(symRepCapabilities.SymmetrixCapability) == 0 {
		// No valid response found, return Not Found
		utils.WriteHTTPError(res, "No valid response from the unisphere", utils.StatusNotFound)
	} else {
		utils.WriteHTTPResponse(res, symRepCapabilities)
	}
}

// ServeVolume - handler function for volume endpoint
func (revProxy *Proxy) ServeVolume(res http.ResponseWriter, req *http.Request) {
	symID, _ := revProxy.getSymID(req)
	err := revProxy.isAuthorized(res, req, symID)
	if err != nil {
		return
	}
	resp, err := revProxy.getResponseIfAuthorised(res, req, symID)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	err = utils.IsValidResponse(resp)
	if err != nil {
		utils.WriteHTTPError(res, err.Error(), resp.StatusCode)
		csmlog.Errorf("Get Volume step fails for: (%s) symID with error (%s)", symID, err.Error())
	} else {
		proxy, err := revProxy.getProxyBySymmID(symID)
		if err != nil {
			utils.WriteHTTPError(res, err.Error(), utils.StatusNotFound)
			csmlog.Errorf("Get Proxy for: (%s) symID with error (%s)", symID, err.Error())
			return
		}
		volumeIterator, err := revProxy.setIteratorID(resp, proxy.URL, symID)
		if err != nil {
			utils.WriteHTTPError(res, err.Error(), utils.StatusInternalError)
			csmlog.Errorf("Setting iterator failed for: (%s) symID with error (%s)", symID, err.Error())
		}
		utils.WriteHTTPResponse(res, volumeIterator)
	}
}

func (revProxy *Proxy) GetVolumes(res http.ResponseWriter, req *http.Request) {
	csmlog.Debugf("Entering GetVolumes function")
	symID, _ := revProxy.getSymID(req)
	csmlog.Debugf("Got symID: %s", symID)
	err := revProxy.isAuthorized(res, req, symID)
	if err != nil {
		csmlog.Errorf("Failed to authorize: %s", err.Error())
		return
	}
	csmlog.Debugf("Authorized successfully")
	resp, err := revProxy.getResponseIfAuthorised(res, req, symID)
	if err != nil {
		csmlog.Errorf("Failed to get response: %s", err.Error())
		return
	}

	csmlog.Debugf("Got response from getResponseIfAuthorised")
	defer resp.Body.Close()
	err = utils.IsValidResponse(resp)
	if err != nil {
		csmlog.Errorf("Invalid response: %s", err.Error())
		utils.WriteHTTPError(res, err.Error(), resp.StatusCode)
		csmlog.Errorf("Get Volume step fails for: (%s) symID with error (%s)", symID, err.Error())
	} else {
		csmlog.Debugf("Response is valid")
		proxy, err := revProxy.getProxyBySymmID(symID)
		if err != nil {
			csmlog.Errorf("Failed to get proxy: %s", err.Error())
			utils.WriteHTTPError(res, err.Error(), utils.StatusNotFound)
			csmlog.Errorf("Get Proxy for: (%s) symID with error (%s)", symID, err.Error())
			return
		}
		csmlog.Debugf("Got proxy successfully")
		volumeList, err := revProxy.setVolumeListID(resp, proxy.URL, symID)
		if err != nil {
			csmlog.Errorf("Failed to set volume list ID: %s", err.Error())
			utils.WriteHTTPError(res, err.Error(), utils.StatusInternalError)
			csmlog.Errorf("Setting iterator failed for: (%s) symID with error (%s)", symID, err.Error())
		}
		csmlog.Debugf("Set volume list ID successfully")
		utils.WriteHTTPResponse(res, volumeList)
	}
	csmlog.Debugf("Exiting GetVolumes function")
}

func (revProxy *Proxy) GetPortGroups(res http.ResponseWriter, req *http.Request) {
	csmlog.Debugf("Entering GetPortGroups function")
	symID, _ := revProxy.getSymID(req)
	csmlog.Debugf("Got symID: %s", symID)
	err := revProxy.isAuthorized(res, req, symID)
	if err != nil {
		csmlog.Errorf("Failed to authorize: %s", err.Error())
		return
	}
	csmlog.Debugf("Authorized successfully")
	resp, err := revProxy.getResponseIfAuthorised(res, req, symID)
	if err != nil {
		csmlog.Errorf("Failed to get response: %s", err.Error())
		return
	}

	csmlog.Debugf("Got response from getResponseIfAuthorised")
	defer resp.Body.Close()
	err = utils.IsValidResponse(resp)
	if err != nil {
		csmlog.Errorf("Invalid response: %s", err.Error())
		utils.WriteHTTPError(res, err.Error(), resp.StatusCode)
		csmlog.Errorf("Get Volume step fails for: (%s) symID with error (%s)", symID, err.Error())
	} else {
		csmlog.Debugf("Response is valid")
		proxy, err := revProxy.getProxyBySymmID(symID)
		if err != nil {
			csmlog.Errorf("Failed to get proxy: %s", err.Error())
			utils.WriteHTTPError(res, err.Error(), utils.StatusNotFound)
			csmlog.Errorf("Get Proxy for: (%s) symID with error (%s)", symID, err.Error())
			return
		}
		csmlog.Debugf("Got proxy successfully")
		portgroups, err := revProxy.setPortGroups(resp, proxy.URL, symID)
		if err != nil {
			csmlog.Errorf("Failed to set port groups: %s", err.Error())
			utils.WriteHTTPError(res, err.Error(), utils.StatusInternalError)
			csmlog.Errorf("Setting iterator failed for: (%s) symID with error (%s)", symID, err.Error())
		}
		csmlog.Debugf("Set port groups successfully")
		utils.WriteHTTPResponse(res, portgroups)
	}
	csmlog.Debugf("Exiting GetPortGroups function")
}
