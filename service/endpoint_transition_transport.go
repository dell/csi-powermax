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
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/dell/csmlog"
	pmax "github.com/dell/gopowermax/v2"
)

// EndpointIDHeader is the reverse-proxy response header that identifies the
// Unisphere endpoint which served a request (ER FR-7.1). Value: "<symID>:<fp8>".
const EndpointIDHeader = "X-Dell-Active-Endpoint-ID"

var endpointIDValuePattern = regexp.MustCompile(`^[0-9]{12}:[0-9a-f]{8}$`)

// endpointTransitionTransport is the Tier 2 (header-assisted) failback detector
// (ER FR-2.2, FR-2.3). It wraps the standard Unisphere client's transport and,
// per array, tracks the endpoint fingerprint reported by the reverse proxy.
// When the fingerprint changes while the cached version is legacy-class
// (below minU4PBackendVersion) it invalidates the cached version so that the
// next CSI RPC re-fetches it and can move to the 10.4 path. It never blocks or
// alters the response.
type endpointTransitionTransport struct {
	base http.RoundTripper
	s    *service
	// client is captured once during createPowerMaxClients and is expected to
	// remain stable for the lifetime of the process. If client recreation is
	// ever added, this transport must be re-installed on the new client.
	client pmax.Pmax

	mu           sync.Mutex
	fingerprints map[string]string
}

func newEndpointTransitionTransport(s *service, client pmax.Pmax, base http.RoundTripper) *endpointTransitionTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &endpointTransitionTransport{base: base, s: s, client: client, fingerprints: make(map[string]string)}
}

// RoundTrip implements http.RoundTripper.
func (t *endpointTransitionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	t.observe(req.Context(), resp)
	return resp, nil
}

func (t *endpointTransitionTransport) fingerprint(symID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.fingerprints[symID]
}

// observe applies the Tier 2 rules to one response.
func (t *endpointTransitionTransport) observe(ctx context.Context, resp *http.Response) {
	value := resp.Header.Get(EndpointIDHeader)
	if value == "" {
		return
	}
	log := csmlog.WithContext(ctx)
	if !endpointIDValuePattern.MatchString(value) {
		log.Warnf("Malformed %s header value ignored", EndpointIDHeader)
		return
	}
	symID, newFP, _ := strings.Cut(value, ":")

	t.mu.Lock()
	oldFP, seen := t.fingerprints[symID]
	t.fingerprints[symID] = newFP
	t.mu.Unlock()
	if !seen || oldFP == newFP {
		return
	}

	vc := t.s.getVersionCache()
	cached, ok := vc.cachedVersion(symID, t.client)
	if !ok {
		log.Debugf("Endpoint fingerprint changed for array %s (%s -> %s); no cached version to refresh", symID, oldFP, newFP)
		return
	}
	if isVersionAtLeast(cached.Version, minU4PBackendVersion) {
		log.Debugf("Endpoint fingerprint changed for array %s (%s -> %s); cached version %q already selects the 10.4 path", symID, oldFP, newFP, cached.Version)
		return
	}
	epoch := t.s.nextTransitionEpoch(symID)
	vc.invalidateForTransition(symID, t.client, triggerHeaderAssisted, epoch)
	fields := transitionLogFields(symID, triggerHeaderAssisted, epoch)
	fields["old_fingerprint"] = oldFP
	fields["new_fingerprint"] = newFP
	fields["old_version"] = cached.Version
	log.WithFields(fields).Infof("Endpoint transition detected for array %s: fingerprint changed while on legacy path. Cache invalidated; the next request re-fetches the version.", symID)
}

// installEndpointTransitionTransport wraps the standard client's transport with
// the Tier 2 detector. It is idempotent and a no-op when no HTTP client exists.
// The 10.4 client is intentionally not wrapped: Tier 2 matters only while an
// array is on the legacy path, when all traffic uses the standard client.
func (s *service) installEndpointTransitionTransport(client pmax.Pmax) {
	if client == nil {
		return
	}
	hc := client.GetHTTPClient()
	if hc == nil {
		return
	}
	if _, ok := hc.Transport.(*endpointTransitionTransport); ok {
		return
	}
	hc.Transport = newEndpointTransitionTransport(s, client, hc.Transport)
}
