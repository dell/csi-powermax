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
	"fmt"
	"net/http"
	"strings"

	"github.com/dell/csi-powermax/v2/pkg/symmetrix"
	pmax "github.com/dell/gopowermax/v2"
	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/cucumber/godog"
	"k8s.io/client-go/tools/record"
)

// versionTransitionState holds the per-scenario simulation state for the
// version_transition.feature steps. The admin client's HTTP client is shared
// across scenarios, so its transport chain is rebuilt for every scenario and
// restored afterwards.
type versionTransitionState struct {
	symID    string
	previous pmax.Pmax
	client   pmax.Pmax
	fake     *fakeUnisphereTransport
	recorder *record.FakeRecorder
	events   []string
	callMark int
}

var vtState *versionTransitionState

// resetVersionTransition puts the array's original client back into the
// symmetrix registry. The simulation never mutates a shared http.Client:
// background workers (for example the deletion worker) read those concurrently.
func (f *feature) resetVersionTransition() {
	if vtState != nil && vtState.previous != nil {
		symmetrix.RemoveClient(vtState.symID)
		_ = symmetrix.Initialize([]string{vtState.symID}, vtState.previous)
	}
	vtState = nil
}

func (f *feature) theTransitionSimulationIsActive() error {
	if f.service == nil || f.service.adminClient == nil {
		return fmt.Errorf("a PowerMax service is required")
	}
	f.resetVersionTransition()
	previous, err := f.service.GetPowerMaxClient(f.symmetrixID)
	if err != nil {
		return fmt.Errorf("per-array client: %w", err)
	}
	// A dedicated client (own http.Client) is built, fully configured, and only
	// then registered, so no goroutine can observe it half-initialised.
	client, err := pmax.NewClientWithArgs(f.service.opts.Endpoint, "version-transition-test", true, false, "")
	if err != nil {
		return fmt.Errorf("create client: %w", err)
	}
	if err = client.Authenticate(context.Background(), &pmax.ConfigConnect{
		Endpoint: f.service.opts.Endpoint,
		Username: f.service.opts.User,
		Password: f.service.opts.Password,
	}); err != nil {
		return fmt.Errorf("authenticate: %w", err)
	}
	hc := client.GetHTTPClient()
	fake := newFakeUnisphereTransport(hc.Transport)
	hc.Transport = fake
	f.service.installEndpointTransitionTransport(client)

	symmetrix.RemoveClient(f.symmetrixID)
	if err = symmetrix.Initialize([]string{f.symmetrixID}, client); err != nil {
		return fmt.Errorf("register client: %w", err)
	}
	vtState = &versionTransitionState{symID: f.symmetrixID, previous: previous, client: client, fake: fake}
	f.service.adminClient104 = client
	return nil
}

func (f *feature) anEndpointEventRecorderIsAttached() error {
	vtState.recorder = record.NewFakeRecorder(20)
	f.service.endpointEventRecorder = vtState.recorder
	return nil
}

func (f *feature) theActiveUnisphereReportsVersion(version, api string) error {
	vtState.fake.reportVersion(version, api)
	return nil
}

func (f *feature) theActiveUnisphereServesThePrivateRoutes() error {
	vtState.fake.failPrivateV1With(0)
	return nil
}

func (f *feature) theActiveUnisphereDoesNotServeThePrivateRoutes() error {
	vtState.fake.failPrivateV1With(http.StatusNotFound)
	return nil
}

func (f *feature) theVersionCacheHolds(version, api string) error {
	client, err := f.service.GetPowerMaxClient(f.symmetrixID)
	if err != nil {
		return err
	}
	f.service.getVersionCache().versionEntries.Store(symmetrixKey(client, f.symmetrixID), &types.VersionDetails{Version: version, APIVersion: api})
	return nil
}

func (f *feature) theActiveUnisphereCannotReportItsVersion() error {
	vtState.fake.failVersionWith(http.StatusServiceUnavailable)
	return nil
}

func (f *feature) theActiveUnisphereCanReportItsVersion() error {
	vtState.fake.failVersionWith(0)
	return nil
}

func (f *feature) theActiveUnisphereIsUnavailable() error {
	vtState.fake.failPrivateV1With(http.StatusBadGateway)
	return nil
}

func (f *feature) theProxyReportsEndpoint(fingerprint string) error {
	vtState.fake.setEndpointHeader(f.symmetrixID + ":" + fingerprint)
	return nil
}

func (f *feature) theProxyDoesNotReportAnEndpoint() error {
	vtState.fake.setEndpointHeader("")
	return nil
}

func (f *feature) theProxyReportsAMalformedEndpoint() error {
	vtState.fake.setEndpointHeader("invalid-no-colon")
	return nil
}

func (f *feature) aRequestPassesThroughTheProxy() error {
	client, err := f.service.GetPowerMaxClient(f.symmetrixID)
	if err != nil {
		return err
	}
	if _, err = client.GetSymmetrixByID(context.Background(), f.symmetrixID); err != nil {
		return fmt.Errorf("request through the proxy failed: %w", err)
	}
	return nil
}

func (f *feature) iNoteThePrivateAPICallCount() error {
	vtState.callMark = vtState.fake.privateV1CallCount()
	return nil
}

func (f *feature) thePrivateAPICallCountIncreasedBy(n int) error {
	got := vtState.fake.privateV1CallCount() - vtState.callMark
	if got != n {
		return fmt.Errorf("expected %d private v1 calls, got %d", n, got)
	}
	return nil
}

func (f *feature) theCachedVersionForTheArrayIs(version string) error {
	client, err := f.service.GetPowerMaxClient(f.symmetrixID)
	if err != nil {
		return err
	}
	cached, ok := f.service.getVersionCache().cachedVersion(f.symmetrixID, client)
	if version == "empty" {
		if ok {
			return fmt.Errorf("expected an empty version cache, found %q", cached.Version)
		}
		return nil
	}
	if !ok || cached.Version != version {
		return fmt.Errorf("expected cached version %q, got %v (cached=%v)", version, cached, ok)
	}
	return nil
}

func (f *feature) drainRecordedEvents() {
	if vtState == nil || vtState.recorder == nil {
		return
	}
	for {
		select {
		case e := <-vtState.recorder.Events:
			vtState.events = append(vtState.events, e)
		default:
			return
		}
	}
}

func (f *feature) anEventMentioningIsEmitted(reason, text string) error {
	f.drainRecordedEvents()
	for _, e := range vtState.events {
		if strings.Contains(e, reason) && strings.Contains(e, text) {
			return nil
		}
	}
	return fmt.Errorf("no %q event containing %q; events: %v", reason, text, vtState.events)
}

func (f *feature) noEventIsEmitted(reason string) error {
	f.drainRecordedEvents()
	for _, e := range vtState.events {
		if strings.Contains(e, reason) {
			return fmt.Errorf("unexpected %q event: %s", reason, e)
		}
	}
	return nil
}

func (f *feature) theEventsContainNoEndpointAddress() error {
	f.drainRecordedEvents()
	for _, e := range vtState.events {
		for _, secret := range []string{"http://", "https://", "127.0.0.1", f.service.opts.Password, f.service.opts.User + ":"} {
			if secret != "" && strings.Contains(e, secret) {
				return fmt.Errorf("event leaks %q: %s", secret, e)
			}
		}
	}
	return nil
}

func registerVersionTransitionSteps(s *godog.ScenarioContext, f *feature) {
	s.Step(`^the Unisphere transition simulation is active$`, f.theTransitionSimulationIsActive)
	s.Step(`^an endpoint event recorder is attached$`, f.anEndpointEventRecorderIsAttached)
	s.Step(`^the active Unisphere reports version "([^"]*)" with API "([^"]*)"$`, f.theActiveUnisphereReportsVersion)
	s.Step(`^the active Unisphere serves the private routes$`, f.theActiveUnisphereServesThePrivateRoutes)
	s.Step(`^the active Unisphere does not serve the private routes$`, f.theActiveUnisphereDoesNotServeThePrivateRoutes)
	s.Step(`^the version cache holds "([^"]*)" with API "([^"]*)"$`, f.theVersionCacheHolds)
	s.Step(`^the active Unisphere cannot report its version$`, f.theActiveUnisphereCannotReportItsVersion)
	s.Step(`^the active Unisphere can report its version$`, f.theActiveUnisphereCanReportItsVersion)
	s.Step(`^the active Unisphere is unavailable$`, f.theActiveUnisphereIsUnavailable)
	s.Step(`^the proxy reports endpoint "([^"]*)"$`, f.theProxyReportsEndpoint)
	s.Step(`^the proxy reports a malformed endpoint$`, f.theProxyReportsAMalformedEndpoint)
	s.Step(`^the proxy does not report an endpoint$`, f.theProxyDoesNotReportAnEndpoint)
	s.Step(`^a request passes through the proxy$`, f.aRequestPassesThroughTheProxy)
	s.Step(`^I note the private API call count$`, f.iNoteThePrivateAPICallCount)
	s.Step(`^the private API call count increased by (\d+)$`, f.thePrivateAPICallCountIncreasedBy)
	s.Step(`^the cached version for the array is "([^"]*)"$`, f.theCachedVersionForTheArrayIs)
	s.Step(`^an "([^"]*)" event mentioning "([^"]*)" is emitted$`, f.anEventMentioningIsEmitted)
	s.Step(`^no "([^"]*)" event is emitted$`, f.noEventIsEmitted)
	s.Step(`^the events contain no endpoint address or credentials$`, f.theEventsContainNoEndpointAddress)
}
