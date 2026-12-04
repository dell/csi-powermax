# Copyright © 2026 Dell Inc. or its subsidiaries. All Rights Reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#      http://www.apache.org/licenses/LICENSE-2.0
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

Feature: PowerMax CSI dynamic Unisphere API version handling
    As a consumer of the CSI interface
    I want the driver to follow the Unisphere version of the active endpoint
    So that provisioning and publishing keep working across failover and failback

@v2.19.0
    Scenario: Tier 1 - 10.4-only CreateVolume 404 falls back to legacy after failover to V10.3.0.9 without a proxy header
        Given a PowerMax service
        And the Unisphere transition simulation is active
        And an endpoint event recorder is attached
        And the active Unisphere reports version "V10.4.0.13" with API "104"
        And I call CreateVolume "warm-volume"
        And a valid CreateVolumeResponse is returned
        And the cached version for the array is "V10.4.0.13"
        When the active Unisphere reports version "V10.3.0.9" with API "103"
        And the active Unisphere does not serve the private routes
        And I note the private API call count
        And I call CreateVolume "failover-volume"
        Then a valid CreateVolumeResponse is returned
        And the private API call count increased by 1
        And the cached version for the array is "V10.3.0.9"
        And an "EndpointBehaviorChanged" event mentioning "V10.4.0.13 → V10.3.0.9" is emitted
        And the events contain no endpoint address or credentials
@v2.19.0
    Scenario: Tier 1 - failover to V10.4.0.2 (API 104, below the 10.4.0.4 threshold) falls back to legacy
        Given a PowerMax service
        And the Unisphere transition simulation is active
        And an endpoint event recorder is attached
        And the active Unisphere reports version "V10.4.0.13" with API "104"
        And I call CreateVolume "warm-volume"
        And a valid CreateVolumeResponse is returned
        When the active Unisphere reports version "V10.4.0.2" with API "104"
        And the active Unisphere does not serve the private routes
        And I call CreateVolume "failover-volume"
        Then a valid CreateVolumeResponse is returned
        And the cached version for the array is "V10.4.0.2"
        And an "EndpointBehaviorChanged" event mentioning "V10.4.0.13 → V10.4.0.2" is emitted
@v2.19.0
    Scenario: Tier 1 - CreateVolume stays on legacy while the pre-10.4.0.4 backup remains active
        Given a PowerMax service
        And the Unisphere transition simulation is active
        And an endpoint event recorder is attached
        And the active Unisphere reports version "V10.3.0.9" with API "103"
        And the active Unisphere does not serve the private routes
        And I note the private API call count
        When I call CreateVolume "legacy-volume-1"
        And I call CreateVolume "legacy-volume-2"
        Then a valid CreateVolumeResponse is returned
        And the private API call count increased by 0
        And no "EndpointBehaviorChanged" event is emitted
@v2.19.0
    Scenario: Tier 2 - failback to V10.4.0.13 is detected from the proxy header and the next CreateVolume uses the 10.4 path
        Given a PowerMax service
        And the Unisphere transition simulation is active
        And an endpoint event recorder is attached
        And the active Unisphere reports version "V10.3.0.9" with API "103"
        And the active Unisphere does not serve the private routes
        And the proxy reports endpoint "e5f60708"
        And I call CreateVolume "backup-volume"
        And a valid CreateVolumeResponse is returned
        And a request passes through the proxy
        And the cached version for the array is "V10.3.0.9"
        When the active Unisphere reports version "V10.4.0.13" with API "104"
        And the active Unisphere serves the private routes
        And the proxy reports endpoint "a1b2c3d4"
        And a request passes through the proxy
        Then the cached version for the array is "empty"
        When I note the private API call count
        And I call CreateVolume "failback-volume"
        Then a valid CreateVolumeResponse is returned
        And the private API call count increased by 1
        And the cached version for the array is "V10.4.0.13"
        And an "EndpointBehaviorChanged" event mentioning "V10.3.0.9 → V10.4.0.13" is emitted
@v2.19.0
    Scenario: Tier 2 - same-version failover on 10.4.0.4+ updates the fingerprint without invalidating
        Given a PowerMax service
        And the Unisphere transition simulation is active
        And an endpoint event recorder is attached
        And the active Unisphere reports version "V10.4.0.13" with API "104"
        And the proxy reports endpoint "a1b2c3d4"
        And I call CreateVolume "warm-volume"
        And a valid CreateVolumeResponse is returned
        When the proxy reports endpoint "e5f60708"
        And a request passes through the proxy
        Then the cached version for the array is "V10.4.0.13"
        And no "EndpointBehaviorChanged" event is emitted
@v2.19.0
    Scenario: Tier 2 - steady state, missing header and malformed header leave the cache untouched
        Given a PowerMax service
        And the Unisphere transition simulation is active
        And an endpoint event recorder is attached
        And the active Unisphere reports version "V10.3.0.9" with API "103"
        And the active Unisphere does not serve the private routes
        And the proxy reports endpoint "a1b2c3d4"
        And I call CreateVolume "warm-volume"
        And a valid CreateVolumeResponse is returned
        When a request passes through the proxy
        And the proxy does not report an endpoint
        And a request passes through the proxy
        And the proxy reports a malformed endpoint
        And a request passes through the proxy
        Then the cached version for the array is "V10.3.0.9"
        And no "EndpointBehaviorChanged" event is emitted
@v2.19.0
    Scenario: Tier 2 - failover between two pre-10.4.0.4 endpoints causes a single harmless re-fetch
        Given a PowerMax service
        And the Unisphere transition simulation is active
        And an endpoint event recorder is attached
        And the active Unisphere reports version "V10.3.0.9" with API "103"
        And the active Unisphere does not serve the private routes
        And the proxy reports endpoint "e5f60708"
        And I call CreateVolume "warm-volume"
        And a valid CreateVolumeResponse is returned
        When the proxy reports endpoint "9a8b7c6d"
        And a request passes through the proxy
        Then the cached version for the array is "empty"
        When I call CreateVolume "next-volume"
        Then a valid CreateVolumeResponse is returned
        And the cached version for the array is "V10.3.0.9"
        And no "EndpointBehaviorChanged" event is emitted
@v2.19.0
    Scenario: Unavailability - endpoint outage is a connectivity error, keeps the cache and emits no behavior event
        Given a PowerMax service
        And the Unisphere transition simulation is active
        And an endpoint event recorder is attached
        And the active Unisphere reports version "V10.4.0.13" with API "104"
        And I call CreateVolume "warm-volume"
        And a valid CreateVolumeResponse is returned
        When the active Unisphere is unavailable
        And I call CreateVolume "outage-volume"
        Then the error contains "Failed to create volume"
        And the cached version for the array is "V10.4.0.13"
        And no "EndpointBehaviorChanged" event is emitted
@v2.19.0
    Scenario: Unavailability - after restoration of a V10.3.0.9 backup the next CreateVolume uses the legacy path
        Given a PowerMax service
        And the Unisphere transition simulation is active
        And an endpoint event recorder is attached
        And the active Unisphere reports version "V10.4.0.13" with API "104"
        And I call CreateVolume "warm-volume"
        And a valid CreateVolumeResponse is returned
        And the active Unisphere is unavailable
        And I call CreateVolume "outage-volume"
        And the error contains "Failed to create volume"
        When the active Unisphere reports version "V10.3.0.9" with API "103"
        And the active Unisphere does not serve the private routes
        And I call CreateVolume "restored-volume"
        Then a valid CreateVolumeResponse is returned
        And the cached version for the array is "V10.3.0.9"
        And an "EndpointBehaviorChanged" event mentioning "V10.4.0.13 → V10.3.0.9" is emitted
@v2.19.0
    Scenario: Safe baseline - a failed version re-fetch after a 404 uses legacy and the event follows the next successful fetch
        Given a PowerMax service
        And the Unisphere transition simulation is active
        And an endpoint event recorder is attached
        And the active Unisphere reports version "V10.4.0.13" with API "104"
        And I call CreateVolume "warm-volume"
        And a valid CreateVolumeResponse is returned
        When the active Unisphere reports version "V10.3.0.9" with API "103"
        And the active Unisphere does not serve the private routes
        And the active Unisphere cannot report its version
        And I call CreateVolume "baseline-volume"
        Then a valid CreateVolumeResponse is returned
        And the cached version for the array is "empty"
        And no "EndpointBehaviorChanged" event is emitted
        When the active Unisphere can report its version
        And I call CreateVolume "recovered-volume"
        Then a valid CreateVolumeResponse is returned
        And the cached version for the array is "V10.3.0.9"
        And an "EndpointBehaviorChanged" event mentioning "V10.4.0.13 → V10.3.0.9" is emitted
@v2.19.0
    Scenario: Tier 1 - 10.4-only PublishMaskingViews 404 falls back to the legacy publisher after failover
        Given a PowerMax service
        And the Unisphere transition simulation is active
        And an endpoint event recorder is attached
        And the active Unisphere reports version "V10.3.0.9" with API "103"
        And the active Unisphere does not serve the private routes
        And I call CreateVolume "publish-volume"
        And a valid CreateVolumeResponse is returned
        And I request a PortGroup
        And I have a Node "node1" with MaskingView
        And the version cache holds "V10.4.0.13" with API "104"
        When I note the private API call count
        And I call PublishVolume with "single-writer" to "node1"
        Then a valid PublishVolumeResponse is returned
        And the private API call count increased by 1
        And the cached version for the array is "V10.3.0.9"
        And an "EndpointBehaviorChanged" event mentioning "V10.4.0.13 → V10.3.0.9" is emitted
