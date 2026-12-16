// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	novaapi "github.com/cobaltcore-dev/cortex/api/external/nova"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/compute"
	scheduling "github.com/cobaltcore-dev/cortex/internal/scheduling/lib"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/nova/crs"
	vmopv1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// mockRunner is a test double for the scheduler the HTTP API depends on. runFunc
// receives the mapped request and returns the result/error the handler sees.
// calls records which runner methods were invoked.
type mockRunner struct {
	runFunc func(ctx context.Context, req compute.PlacementRequest) (compute.PlacementResult, error)
	calls   []string
}

func (m *mockRunner) Run(ctx context.Context, req compute.PlacementRequest, _ compute.PreHook, post compute.PostHook) (compute.PlacementResult, error) {
	m.calls = append(m.calls, "Run")
	result, err := m.result(ctx, req)
	if post != nil {
		return result, post(ctx, req, result, err)
	}
	return result, err
}

func (m *mockRunner) RunWithoutLock(ctx context.Context, req compute.PlacementRequest, _ compute.PreHook, _ compute.PostHook) (compute.PlacementResult, error) {
	m.calls = append(m.calls, "RunWithoutLock")
	return m.result(ctx, req)
}

func (m *mockRunner) result(ctx context.Context, req compute.PlacementRequest) (compute.PlacementResult, error) {
	if m.runFunc != nil {
		return m.runFunc(ctx, req)
	}
	return compute.PlacementResult{}, nil
}

func (m *mockRunner) Locked(ctx context.Context, fn func(ctx context.Context) error) error {
	m.calls = append(m.calls, "Lock")
	defer func() { m.calls = append(m.calls, "Unlock") }()
	return fn(ctx)
}

// newTestAPI builds an *httpAPI with the given config and mock runner, leaving
// the side-effect handlers nil.
func newTestAPI(config HTTPAPIConfig, r runner) *httpAPI {
	return &httpAPI{
		monitor:    scheduling.NewSchedulerMonitor(),
		scheduler:  r,
		azResolver: noopAZResolver{},
		config:     config,
	}
}

// newTestAPIWithScheduler builds an *httpAPI over a real compute.Placement plus
// the CR recorder and feature gates, for tests that exercise committed-resource
// tracking in recordPlacement end-to-end.
func newTestAPIWithScheduler(config HTTPAPIConfig, scheduler runner, crRecorder crs.Recorder, featureGates FeatureGates) *httpAPI {
	return &httpAPI{
		monitor:      scheduling.NewSchedulerMonitor(),
		scheduler:    scheduler,
		azResolver:   noopAZResolver{},
		crRecorder:   crRecorder,
		featureGates: featureGates,
		config:       config,
	}
}

// noopAZResolver is an AZResolver that leaves the request untouched, for tests
// that don't exercise region/AZ resolution.
type noopAZResolver struct{}

func (noopAZResolver) Resolve(context.Context, *compute.PlacementRequest) error { return nil }
func (noopAZResolver) ResolveHost(context.Context, *compute.PlacementRequest, string) error {
	return nil
}

// passthroughGatherer is a CandidateGatherer that leaves the request's hosts
// unchanged (tests seed their own host sets).
type passthroughGatherer struct{}

func (passthroughGatherer) MutateWithAllCandidates(context.Context, *compute.PlacementRequest) error {
	return nil
}

// stubAZResolver is a test double for AZResolver that writes fixed values onto
// the request and records that it was called.
type stubAZResolver struct {
	region, az string
	err        error
	called     bool
	gotUUID    string
}

func (s *stubAZResolver) Resolve(_ context.Context, req *compute.PlacementRequest) error {
	s.called = true
	s.gotUUID = req.InstanceUUID
	if s.err != nil {
		return s.err
	}
	req.Region, req.AvailabilityZone = s.region, s.az
	return nil
}

func (s *stubAZResolver) ResolveHost(_ context.Context, req *compute.PlacementRequest, _ string) error {
	req.Region, req.AvailabilityZone = s.region, s.az
	return s.err
}

func TestNewAPI(t *testing.T) {
	r := &mockRunner{}

	httpAPI := newTestAPI(HTTPAPIConfig{}, r)

	if httpAPI.scheduler != r {
		t.Error("scheduler (runner) not set correctly")
	}
	if httpAPI.monitor.ApiRequestsTimer == nil {
		t.Error("Monitor not initialized")
	}
}

func TestHTTPAPI_Init(t *testing.T) {
	var api HTTPAPI = newTestAPI(HTTPAPIConfig{}, &mockRunner{})

	mux := http.NewServeMux()
	api.Init(mux)

	// Test that the handler is registered by making a request
	req := httptest.NewRequest(http.MethodGet, "/scheduler/nova/external", http.NoBody)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	// Should get method not allowed since we're using GET instead of POST
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("Expected status %d, got %d", http.StatusMethodNotAllowed, w.Code)
	}
}

func TestHTTPAPI_canRunScheduler(t *testing.T) {
	api := newTestAPI(HTTPAPIConfig{}, &mockRunner{})

	tests := []struct {
		name        string
		requestData novaapi.ExternalSchedulerRequest
		expectedOk  bool
		expectedMsg string
	}{
		{
			name: "valid request",
			requestData: novaapi.ExternalSchedulerRequest{
				Hosts: []novaapi.ExternalSchedulerHost{
					{ComputeHost: "host1"},
					{ComputeHost: "host2"},
				},
				Weights: map[string]float64{
					"host1": 1.0,
					"host2": 2.0,
				},
			},
			expectedOk: true,
		},
		{
			name: "missing weight for host",
			requestData: novaapi.ExternalSchedulerRequest{
				Hosts: []novaapi.ExternalSchedulerHost{
					{ComputeHost: "host1"},
					{ComputeHost: "host2"},
				},
				Weights: map[string]float64{
					"host1": 1.0,
				},
			},
			expectedOk:  false,
			expectedMsg: "missing weight for host",
		},
		{
			name: "weight for unknown host",
			requestData: novaapi.ExternalSchedulerRequest{
				Hosts: []novaapi.ExternalSchedulerHost{
					{ComputeHost: "host1"},
				},
				Weights: map[string]float64{
					"host1":   1.0,
					"unknown": 2.0,
				},
			},
			expectedOk:  false,
			expectedMsg: "weight assigned to unknown host",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, reason := api.canRunScheduler(tt.requestData)

			if ok != tt.expectedOk {
				t.Errorf("Expected ok=%v, got %v", tt.expectedOk, ok)
			}

			if !tt.expectedOk && reason != tt.expectedMsg {
				t.Errorf("Expected reason '%s', got '%s'", tt.expectedMsg, reason)
			}
		})
	}
}

func TestHTTPAPI_NovaExternalScheduler(t *testing.T) {
	tests := []struct {
		name               string
		method             string
		body               string
		processDecisionErr error
		result             *compute.PlacementResult
		expectedStatus     int
		expectedHosts      []string
	}{
		{
			name:           "invalid method",
			method:         http.MethodGet,
			expectedStatus: http.StatusMethodNotAllowed,
		},
		{
			name:           "invalid JSON body",
			method:         http.MethodPost,
			body:           "invalid json",
			expectedStatus: http.StatusBadRequest,
		},
		{
			name:   "valid request with successful processing",
			method: http.MethodPost,
			body: func() string {
				req := novaapi.ExternalSchedulerRequest{
					Spec: novaapi.NovaObject[novaapi.NovaSpec]{
						Data: novaapi.NovaSpec{
							InstanceUUID: "test-uuid",
						},
					},
					Hosts: []novaapi.ExternalSchedulerHost{
						{ComputeHost: "host1"},
					},
					Weights: map[string]float64{
						"host1": 1.0,
					},
					Pipeline: "test-pipeline",
				}
				data, err := json.Marshal(req)
				if err != nil {
					t.Fatalf("Failed to marshal request data: %v", err)
				}
				return string(data)
			}(),
			result: &compute.PlacementResult{
				OrderedHosts: []string{"host1"},
			},
			expectedStatus: http.StatusOK,
			expectedHosts:  []string{"host1"},
		},
		{
			name:   "processing error",
			method: http.MethodPost,
			body: func() string {
				req := novaapi.ExternalSchedulerRequest{
					Spec: novaapi.NovaObject[novaapi.NovaSpec]{
						Data: novaapi.NovaSpec{
							InstanceUUID: "test-uuid",
						},
					},
					Hosts: []novaapi.ExternalSchedulerHost{
						{ComputeHost: "host1"},
					},
					Weights: map[string]float64{
						"host1": 1.0,
					},
					Pipeline: "test-pipeline",
				}
				data, err := json.Marshal(req)
				if err != nil {
					t.Fatalf("Failed to marshal request data: %v", err)
				}
				return string(data)
			}(),
			processDecisionErr: errors.New("processing failed"),
			expectedStatus:     http.StatusInternalServerError,
		},
		{
			name:   "decision failed",
			method: http.MethodPost,
			body: func() string {
				req := novaapi.ExternalSchedulerRequest{
					Spec: novaapi.NovaObject[novaapi.NovaSpec]{
						Data: novaapi.NovaSpec{
							InstanceUUID: "test-uuid",
						},
					},
					Hosts: []novaapi.ExternalSchedulerHost{
						{ComputeHost: "host1"},
					},
					Weights: map[string]float64{
						"host1": 1.0,
					},
					Pipeline: "test-pipeline",
				}
				data, err := json.Marshal(req)
				if err != nil {
					t.Fatalf("Failed to marshal request data: %v", err)
				}
				return string(data)
			}(),
			processDecisionErr: errors.New("scheduling failed"),
			expectedStatus:     http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &mockRunner{
				runFunc: func(_ context.Context, _ compute.PlacementRequest) (compute.PlacementResult, error) {
					if tt.processDecisionErr != nil {
						return compute.PlacementResult{}, tt.processDecisionErr
					}
					if tt.result != nil {
						return *tt.result, nil
					}
					return compute.PlacementResult{}, nil
				},
			}

			api := newTestAPI(HTTPAPIConfig{}, r)

			var body *strings.Reader
			if tt.body != "" {
				body = strings.NewReader(tt.body)
			} else {
				body = strings.NewReader("")
			}

			req := httptest.NewRequest(tt.method, "/scheduler/nova/external", body)
			w := httptest.NewRecorder()

			api.NovaExternalScheduler(w, req)

			if w.Code != tt.expectedStatus {
				t.Errorf("Expected status %d, got %d", tt.expectedStatus, w.Code)
			}

			if tt.expectedStatus == http.StatusOK && len(tt.expectedHosts) > 0 {
				var response novaapi.ExternalSchedulerResponse
				if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
					t.Fatalf("Failed to decode response: %v", err)
				}

				if len(response.Hosts) != len(tt.expectedHosts) {
					t.Errorf("Expected %d hosts, got %d", len(tt.expectedHosts), len(response.Hosts))
				}

				for i, expectedHost := range tt.expectedHosts {
					if i < len(response.Hosts) && response.Hosts[i] != expectedHost {
						t.Errorf("Expected host[%d] = %s, got %s", i, expectedHost, response.Hosts[i])
					}
				}
			}
		})
	}
}

func TestHTTPAPI_NovaExternalScheduler_EmptyHostsSerializedAsArray(t *testing.T) {
	// When the pipeline filters out all hosts, OrderedHosts is nil. The
	// response must serialize hosts as an empty array, not null, since Nova's
	// schema requires an array.
	r := &mockRunner{
		runFunc: func(context.Context, compute.PlacementRequest) (compute.PlacementResult, error) {
			return compute.PlacementResult{OrderedHosts: nil}, nil
		},
	}
	api := newTestAPI(HTTPAPIConfig{}, r)

	req := novaapi.ExternalSchedulerRequest{
		Spec: novaapi.NovaObject[novaapi.NovaSpec]{
			Data: novaapi.NovaSpec{InstanceUUID: "test-uuid"},
		},
		Hosts:    []novaapi.ExternalSchedulerHost{{ComputeHost: "host1"}},
		Weights:  map[string]float64{"host1": 1.0},
		Pipeline: "test-pipeline",
	}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("Failed to marshal request data: %v", err)
	}

	httpReq := httptest.NewRequest(http.MethodPost, "/scheduler/nova/external", strings.NewReader(string(data)))
	w := httptest.NewRecorder()
	api.NovaExternalScheduler(w, httpReq)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected status %d, got %d", http.StatusOK, w.Code)
	}
	body := strings.TrimSpace(w.Body.String())
	if strings.Contains(body, "null") {
		t.Errorf("Expected hosts to serialize as array, got %q", body)
	}
	if body != `{"hosts":[]}` {
		t.Errorf("Expected body %q, got %q", `{"hosts":[]}`, body)
	}
}

func TestHTTPAPI_NovaExternalScheduler_RequestMapping(t *testing.T) {
	var captured compute.PlacementRequest
	r := &mockRunner{
		runFunc: func(_ context.Context, req compute.PlacementRequest) (compute.PlacementResult, error) {
			captured = req
			return compute.PlacementResult{OrderedHosts: []string{"host1"}}, nil
		},
	}

	api := newTestAPI(HTTPAPIConfig{}, r)

	requestData := novaapi.ExternalSchedulerRequest{
		Spec: novaapi.NovaObject[novaapi.NovaSpec]{
			Data: novaapi.NovaSpec{
				InstanceUUID: "test-uuid-123",
			},
		},
		Hosts: []novaapi.ExternalSchedulerHost{
			{ComputeHost: "host1"},
		},
		Weights: map[string]float64{
			"host1": 1.0,
		},
		Pipeline: "test-pipeline",
	}

	body, err := json.Marshal(requestData)
	if err != nil {
		t.Fatalf("Failed to marshal request data: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/scheduler/nova/external", bytes.NewReader(body))
	w := httptest.NewRecorder()

	api.NovaExternalScheduler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected status %d, got %d", http.StatusOK, w.Code)
	}

	// Verify the handler mapped the wire request into the typed scheduler request.
	if captured.Pipeline != "test-pipeline" {
		t.Errorf("Expected pipeline 'test-pipeline', got %s", captured.Pipeline)
	}
	if captured.InstanceUUID != "test-uuid-123" {
		t.Errorf("Expected instance UUID 'test-uuid-123', got %s", captured.InstanceUUID)
	}
	// No explicit _nova_check_type hint means the handler defaults to the create intent.
	if captured.Intent != novaapi.CreateIntent {
		t.Errorf("Expected intent %s, got %s", novaapi.CreateIntent, captured.Intent)
	}
}

func TestHTTPAPI_NovaExternalScheduler_ForcedDestination(t *testing.T) {
	forceHosts := []string{"host2"}
	requestData := novaapi.ExternalSchedulerRequest{
		Spec: novaapi.NovaObject[novaapi.NovaSpec]{
			Data: novaapi.NovaSpec{
				InstanceUUID: "test-uuid",
				ForceHosts:   &forceHosts,
			},
		},
		Hosts: []novaapi.ExternalSchedulerHost{
			{ComputeHost: "host1", HypervisorHostname: "domain-c1"},
			{ComputeHost: "host2", HypervisorHostname: "domain-c2"},
		},
		Weights: map[string]float64{
			"host1": 1.0,
			"host2": 2.0,
		},
	}

	schedulerCalled := false
	r := &mockRunner{
		runFunc: func(context.Context, compute.PlacementRequest) (compute.PlacementResult, error) {
			schedulerCalled = true
			return compute.PlacementResult{}, nil
		},
	}
	api := newTestAPI(HTTPAPIConfig{}, r)

	body, err := json.Marshal(requestData)
	if err != nil {
		t.Fatalf("Failed to marshal request data: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/scheduler/nova/external", bytes.NewReader(body))
	w := httptest.NewRecorder()

	api.NovaExternalScheduler(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected status %d, got %d", http.StatusOK, w.Code)
	}
	if schedulerCalled {
		t.Error("scheduler should not be called for forced destination requests")
	}
	var response novaapi.ExternalSchedulerResponse
	if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}
	if len(response.Hosts) != 1 || response.Hosts[0] != "host2" {
		t.Errorf("Expected hosts [host2], got %v", response.Hosts)
	}
}

func TestHTTPAPI_NovaExternalScheduler_ForcedDestinationNoWeights(t *testing.T) {
	forceHosts := []string{"host2"}
	requestData := novaapi.ExternalSchedulerRequest{
		Spec: novaapi.NovaObject[novaapi.NovaSpec]{
			Data: novaapi.NovaSpec{
				InstanceUUID: "test-uuid",
				ForceHosts:   &forceHosts,
			},
		},
		Hosts: []novaapi.ExternalSchedulerHost{
			{ComputeHost: "host1", HypervisorHostname: "domain-c1"},
			{ComputeHost: "host2", HypervisorHostname: "domain-c2"},
		},
		// Weights intentionally omitted — Nova does not always send them
		// for forced-destination requests.
	}

	schedulerCalled := false
	r := &mockRunner{
		runFunc: func(context.Context, compute.PlacementRequest) (compute.PlacementResult, error) {
			schedulerCalled = true
			return compute.PlacementResult{}, nil
		},
	}
	api := newTestAPI(HTTPAPIConfig{}, r)

	body, err := json.Marshal(requestData)
	if err != nil {
		t.Fatalf("Failed to marshal request data: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/scheduler/nova/external", bytes.NewReader(body))
	w := httptest.NewRecorder()

	api.NovaExternalScheduler(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected status %d, got %d (forced destination with no weights must not be rejected)", http.StatusOK, w.Code)
	}
	if schedulerCalled {
		t.Error("scheduler should not be called for forced destination requests")
	}
	var response novaapi.ExternalSchedulerResponse
	if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}
	if len(response.Hosts) != 1 || response.Hosts[0] != "host2" {
		t.Errorf("Expected hosts [host2], got %v", response.Hosts)
	}
}

func TestHTTPAPI_NovaExternalScheduler_ForcedDestinationDisabled(t *testing.T) {
	forceHosts := []string{"host2"}
	requestData := novaapi.ExternalSchedulerRequest{
		Spec: novaapi.NovaObject[novaapi.NovaSpec]{
			Data: novaapi.NovaSpec{
				InstanceUUID: "test-uuid",
				ForceHosts:   &forceHosts,
			},
		},
		Hosts: []novaapi.ExternalSchedulerHost{
			{ComputeHost: "host1", HypervisorHostname: "domain-c1"},
			{ComputeHost: "host2", HypervisorHostname: "domain-c2"},
		},
		Weights: map[string]float64{
			"host1": 1.0,
			"host2": 2.0,
		},
		Pipeline: "test-pipeline",
	}

	schedulerCalled := false
	r := &mockRunner{
		runFunc: func(context.Context, compute.PlacementRequest) (compute.PlacementResult, error) {
			schedulerCalled = true
			return compute.PlacementResult{}, nil
		},
	}
	disabled := false
	api := newTestAPI(HTTPAPIConfig{ForcedDestinationEnabled: &disabled}, r)

	body, err := json.Marshal(requestData)
	if err != nil {
		t.Fatalf("Failed to marshal request data: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/scheduler/nova/external", bytes.NewReader(body))
	w := httptest.NewRecorder()

	api.NovaExternalScheduler(w, req)

	if !schedulerCalled {
		t.Error("scheduler should be called when forced destination is disabled")
	}
}

func TestLimitHostsToRequest(t *testing.T) {
	tests := []struct {
		name          string
		request       novaapi.ExternalSchedulerRequest
		hosts         []string
		expectedHosts []string
	}{
		{
			name: "all hosts in request",
			request: novaapi.ExternalSchedulerRequest{
				Hosts: []novaapi.ExternalSchedulerHost{
					{ComputeHost: "host1"},
					{ComputeHost: "host2"},
					{ComputeHost: "host3"},
				},
			},
			hosts:         []string{"host1", "host2", "host3"},
			expectedHosts: []string{"host1", "host2", "host3"},
		},
		{
			name: "some hosts not in request - filtered out",
			request: novaapi.ExternalSchedulerRequest{
				Hosts: []novaapi.ExternalSchedulerHost{
					{ComputeHost: "host1"},
					{ComputeHost: "host3"},
				},
			},
			hosts:         []string{"host1", "host2", "host3"},
			expectedHosts: []string{"host1", "host3"},
		},
		{
			name: "no hosts in request - all filtered out",
			request: novaapi.ExternalSchedulerRequest{
				Hosts: []novaapi.ExternalSchedulerHost{},
			},
			hosts:         []string{"host1", "host2"},
			expectedHosts: nil,
		},
		{
			name: "empty hosts input",
			request: novaapi.ExternalSchedulerRequest{
				Hosts: []novaapi.ExternalSchedulerHost{
					{ComputeHost: "host1"},
					{ComputeHost: "host2"},
				},
			},
			hosts:         []string{},
			expectedHosts: nil,
		},
		{
			name: "nil hosts input",
			request: novaapi.ExternalSchedulerRequest{
				Hosts: []novaapi.ExternalSchedulerHost{
					{ComputeHost: "host1"},
				},
			},
			hosts:         nil,
			expectedHosts: nil,
		},
		{
			name: "preserves order of input hosts",
			request: novaapi.ExternalSchedulerRequest{
				Hosts: []novaapi.ExternalSchedulerHost{
					{ComputeHost: "host1"},
					{ComputeHost: "host2"},
					{ComputeHost: "host3"},
				},
			},
			hosts:         []string{"host3", "host1", "host2"},
			expectedHosts: []string{"host3", "host1", "host2"},
		},
		{
			name: "duplicate hosts in input - all kept if in request",
			request: novaapi.ExternalSchedulerRequest{
				Hosts: []novaapi.ExternalSchedulerHost{
					{ComputeHost: "host1"},
					{ComputeHost: "host2"},
				},
			},
			hosts:         []string{"host1", "host1", "host2"},
			expectedHosts: []string{"host1", "host1", "host2"},
		},
		{
			name: "host only in response not in request - filtered out",
			request: novaapi.ExternalSchedulerRequest{
				Hosts: []novaapi.ExternalSchedulerHost{
					{ComputeHost: "host1"},
				},
			},
			hosts:         []string{"host1", "unknown-host"},
			expectedHosts: []string{"host1"},
		},
		{
			name: "all hosts unknown - all filtered out",
			request: novaapi.ExternalSchedulerRequest{
				Hosts: []novaapi.ExternalSchedulerHost{
					{ComputeHost: "host1"},
					{ComputeHost: "host2"},
				},
			},
			hosts:         []string{"unknown1", "unknown2"},
			expectedHosts: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := limitHostsToRequest(tt.request, tt.hosts)

			if len(result) != len(tt.expectedHosts) {
				t.Errorf("expected %d hosts, got %d", len(tt.expectedHosts), len(result))
				return
			}

			for i, expectedHost := range tt.expectedHosts {
				if result[i] != expectedHost {
					t.Errorf("expected host[%d] = %s, got %s", i, expectedHost, result[i])
				}
			}
		})
	}
}

func TestHTTPAPI_inferPipelineName(t *testing.T) {
	api := newTestAPI(HTTPAPIConfig{}, &mockRunner{})

	tests := []struct {
		name           string
		requestData    novaapi.ExternalSchedulerRequest
		expectedResult string
		expectErr      bool
		errContains    string
	}{
		// KVM/QEMU general purpose tests
		{
			name: "qemu hypervisor general purpose",
			requestData: novaapi.ExternalSchedulerRequest{
				Spec: novaapi.NovaObject[novaapi.NovaSpec]{
					Data: novaapi.NovaSpec{
						Flavor: novaapi.NovaObject[novaapi.NovaFlavor]{
							Data: novaapi.NovaFlavor{
								ExtraSpecs: map[string]string{
									"capabilities:hypervisor_type":     "qemu",
									"trait:CUSTOM_HANA_EXCLUSIVE_HOST": "forbidden",
								},
							},
						},
					},
				},
			},
			expectedResult: "kvm-general-purpose-load-balancing",
			expectErr:      false,
		},
		{
			name: "QEMU hypervisor uppercase general purpose",
			requestData: novaapi.ExternalSchedulerRequest{
				Spec: novaapi.NovaObject[novaapi.NovaSpec]{
					Data: novaapi.NovaSpec{
						Flavor: novaapi.NovaObject[novaapi.NovaFlavor]{
							Data: novaapi.NovaFlavor{
								ExtraSpecs: map[string]string{
									"capabilities:hypervisor_type":     "QEMU",
									"trait:CUSTOM_HANA_EXCLUSIVE_HOST": "forbidden",
								},
							},
						},
					},
				},
			},
			expectedResult: "kvm-general-purpose-load-balancing",
			expectErr:      false,
		},
		// KVM/QEMU HANA tests
		{
			name: "qemu hypervisor HANA",
			requestData: novaapi.ExternalSchedulerRequest{
				Spec: novaapi.NovaObject[novaapi.NovaSpec]{
					Data: novaapi.NovaSpec{
						Flavor: novaapi.NovaObject[novaapi.NovaFlavor]{
							Data: novaapi.NovaFlavor{
								ExtraSpecs: map[string]string{
									"capabilities:hypervisor_type":     "qemu",
									"trait:CUSTOM_HANA_EXCLUSIVE_HOST": "required",
								},
							},
						},
					},
				},
			},
			expectedResult: "kvm-hana-bin-packing",
			expectErr:      false,
		},
		// CH hypervisor tests
		{
			name: "ch hypervisor general purpose",
			requestData: novaapi.ExternalSchedulerRequest{
				Spec: novaapi.NovaObject[novaapi.NovaSpec]{
					Data: novaapi.NovaSpec{
						Flavor: novaapi.NovaObject[novaapi.NovaFlavor]{
							Data: novaapi.NovaFlavor{
								ExtraSpecs: map[string]string{
									"capabilities:hypervisor_type":     "ch",
									"trait:CUSTOM_HANA_EXCLUSIVE_HOST": "forbidden",
								},
							},
						},
					},
				},
			},
			expectedResult: "kvm-general-purpose-load-balancing",
			expectErr:      false,
		},
		{
			name: "ch hypervisor HANA",
			requestData: novaapi.ExternalSchedulerRequest{
				Spec: novaapi.NovaObject[novaapi.NovaSpec]{
					Data: novaapi.NovaSpec{
						Flavor: novaapi.NovaObject[novaapi.NovaFlavor]{
							Data: novaapi.NovaFlavor{
								ExtraSpecs: map[string]string{
									"capabilities:hypervisor_type":     "ch",
									"trait:CUSTOM_HANA_EXCLUSIVE_HOST": "required",
								},
							},
						},
					},
				},
			},
			expectedResult: "kvm-hana-bin-packing",
			expectErr:      false,
		},
		// VMware tests
		{
			name: "vmware hypervisor general purpose",
			requestData: novaapi.ExternalSchedulerRequest{
				Spec: novaapi.NovaObject[novaapi.NovaSpec]{
					Data: novaapi.NovaSpec{
						Flavor: novaapi.NovaObject[novaapi.NovaFlavor]{
							Data: novaapi.NovaFlavor{
								ExtraSpecs: map[string]string{
									"capabilities:hypervisor_type":     "VMware vCenter Server",
									"trait:CUSTOM_HANA_EXCLUSIVE_HOST": "forbidden",
								},
							},
						},
					},
				},
			},
			expectedResult: "vmware-general-purpose-load-balancing",
			expectErr:      false,
		},
		{
			name: "vmware hypervisor HANA",
			requestData: novaapi.ExternalSchedulerRequest{
				Spec: novaapi.NovaObject[novaapi.NovaSpec]{
					Data: novaapi.NovaSpec{
						Flavor: novaapi.NovaObject[novaapi.NovaFlavor]{
							Data: novaapi.NovaFlavor{
								ExtraSpecs: map[string]string{
									"capabilities:hypervisor_type":     "VMware vCenter Server",
									"trait:CUSTOM_HANA_EXCLUSIVE_HOST": "required",
								},
							},
						},
					},
				},
			},
			expectedResult: "vmware-hana-bin-packing",
			expectErr:      false,
		},
		// Error cases
		{
			name: "missing hypervisor_type",
			requestData: novaapi.ExternalSchedulerRequest{
				Spec: novaapi.NovaObject[novaapi.NovaSpec]{
					Data: novaapi.NovaSpec{
						Flavor: novaapi.NovaObject[novaapi.NovaFlavor]{
							Data: novaapi.NovaFlavor{
								ExtraSpecs: map[string]string{
									"trait:CUSTOM_HANA_EXCLUSIVE_HOST": "forbidden",
								},
							},
						},
					},
				},
			},
			expectErr:   true,
			errContains: "failed to determine hypervisor type from request data",
		},
		{
			name: "unsupported hypervisor_type",
			requestData: novaapi.ExternalSchedulerRequest{
				Spec: novaapi.NovaObject[novaapi.NovaSpec]{
					Data: novaapi.NovaSpec{
						Flavor: novaapi.NovaObject[novaapi.NovaFlavor]{
							Data: novaapi.NovaFlavor{
								ExtraSpecs: map[string]string{
									"capabilities:hypervisor_type":     "unknown-hypervisor",
									"trait:CUSTOM_HANA_EXCLUSIVE_HOST": "forbidden",
								},
							},
						},
					},
				},
			},
			expectErr:   true,
			errContains: "failed to determine hypervisor type from request data",
		},
		{
			name: "missing flavor type trait",
			requestData: novaapi.ExternalSchedulerRequest{
				Spec: novaapi.NovaObject[novaapi.NovaSpec]{
					Data: novaapi.NovaSpec{
						Flavor: novaapi.NovaObject[novaapi.NovaFlavor]{
							Data: novaapi.NovaFlavor{
								ExtraSpecs: map[string]string{
									"capabilities:hypervisor_type": "qemu",
								},
							},
						},
					},
				},
			},
			expectErr:      false, // should infer general purpose.
			expectedResult: "kvm-general-purpose-load-balancing",
			errContains:    "",
		},
		{
			name: "unsupported flavor type trait value",
			requestData: novaapi.ExternalSchedulerRequest{
				Spec: novaapi.NovaObject[novaapi.NovaSpec]{
					Data: novaapi.NovaSpec{
						Flavor: novaapi.NovaObject[novaapi.NovaFlavor]{
							Data: novaapi.NovaFlavor{
								ExtraSpecs: map[string]string{
									"capabilities:hypervisor_type":     "qemu",
									"trait:CUSTOM_HANA_EXCLUSIVE_HOST": "invalid",
								},
							},
						},
					},
				},
			},
			expectErr:   true,
			errContains: "failed to determine flavor type from request data",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := api.inferPipelineName(tt.requestData)

			if tt.expectErr {
				if err == nil {
					t.Error("expected error but got none")
				} else if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("expected error to contain '%s', got '%s'", tt.errContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				if result != tt.expectedResult {
					t.Errorf("expected pipeline name '%s', got '%s'", tt.expectedResult, result)
				}
			}
		})
	}
}

// TestNovaExternalScheduler_ResolvesAZForInitialPlacement verifies that a
// KVM create request without an availability zone has its region/az resolved up
// front, the resolved zone constrains the pipeline request, and the resolved
// region/az is written to the VM resource (no host inference).
func TestNovaExternalScheduler_ResolvesAZForInitialPlacement(t *testing.T) {
	scheme := vmTestScheme(t)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&vmopv1alpha1.VirtualMachine{}).
		Build()

	resolver := &stubAZResolver{region: "region-9", az: "az-9"}

	var gotReq compute.PlacementRequest
	runner := &mockRunner{runFunc: func(_ context.Context, req compute.PlacementRequest) (compute.PlacementResult, error) {
		gotReq = req
		targetHost := "compute-x"
		return compute.PlacementResult{TargetHost: &targetHost, OrderedHosts: []string{targetHost}}, nil
	}}

	api := &httpAPI{
		monitor:      scheduling.NewSchedulerMonitor(),
		scheduler:    runner,
		vmHandler:    &VirtualMachineHandler{Client: fakeClient},
		azResolver:   resolver,
		featureGates: FeatureGates{VirtualMachineCreation: true},
	}

	reqData := novaapi.ExternalSchedulerRequest{}
	reqData.Spec.Data.InstanceUUID = "vm-create-1"
	reqData.Spec.Data.Flavor.Data.ExtraSpecs = map[string]string{"capabilities:hypervisor_type": "QEMU"}

	body, err := json.Marshal(reqData)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	r := httptest.NewRequest(http.MethodPost, "/scheduler/nova/external", bytes.NewReader(body))
	w := httptest.NewRecorder()
	api.NovaExternalScheduler(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", w.Code, w.Body.String())
	}
	if !resolver.called || resolver.gotUUID != "vm-create-1" {
		t.Errorf("resolver called=%v uuid=%q", resolver.called, resolver.gotUUID)
	}
	if gotReq.AvailabilityZone != "az-9" || gotReq.Region != "region-9" {
		t.Errorf("pipeline request az/region = %q/%q, want az-9/region-9", gotReq.AvailabilityZone, gotReq.Region)
	}

	vm := &vmopv1alpha1.VirtualMachine{}
	if err := fakeClient.Get(context.Background(), client.ObjectKey{Name: "vm-create-1"}, vm); err != nil {
		t.Fatalf("get created vm: %v", err)
	}
	if vm.Spec.Region != "region-9" || vm.Spec.AZ != "az-9" {
		t.Errorf("vm region/az = %q/%q, want region-9/az-9", vm.Spec.Region, vm.Spec.AZ)
	}
}

// TestNovaExternalScheduler_FailedPipelineRecordsVM verifies that a failed KVM
// pipeline run still records the scheduling error on the VM resource, while the
// request itself fails.
func TestNovaExternalScheduler_FailedPipelineRecordsVM(t *testing.T) {
	fakeClient := fake.NewClientBuilder().WithScheme(vmTestScheme(t)).Build()
	api := &httpAPI{
		monitor: scheduling.NewSchedulerMonitor(),
		scheduler: &mockRunner{runFunc: func(context.Context, compute.PlacementRequest) (compute.PlacementResult, error) {
			return compute.PlacementResult{}, errors.New("boom")
		}},
		vmHandler:    &VirtualMachineHandler{Client: fakeClient},
		azResolver:   &stubAZResolver{region: "region-9", az: "az-9"},
		featureGates: FeatureGates{VirtualMachineCreation: true},
	}
	reqData := novaapi.ExternalSchedulerRequest{}
	reqData.Spec.Data.InstanceUUID = "vm-failed-1"
	reqData.Spec.Data.Flavor.Data.ExtraSpecs = map[string]string{"capabilities:hypervisor_type": "QEMU"}
	body, err := json.Marshal(reqData)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	w := httptest.NewRecorder()
	api.NovaExternalScheduler(w, httptest.NewRequest(http.MethodPost, "/scheduler/nova/external", bytes.NewReader(body)))

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body: %s)", w.Code, w.Body.String())
	}
	vm := &vmopv1alpha1.VirtualMachine{}
	if err := fakeClient.Get(context.Background(), client.ObjectKey{Name: "vm-failed-1"}, vm); err != nil {
		t.Fatalf("get created vm: %v", err)
	}
	if vm.Spec.Cortex.SchedulingError != "boom" || vm.Spec.AZ != "az-9" {
		t.Errorf("schedulingError/az = %q/%q, want boom/az-9", vm.Spec.Cortex.SchedulingError, vm.Spec.AZ)
	}
}

// TestNovaExternalScheduler_KVMVersusVMware verifies that only KVM placements
// touch resources (VM resource, committed resources), always under the
// scheduler lock, also for forced destinations that skip the pipeline. VMware
// placements run without the lock and touch nothing.
func TestNovaExternalScheduler_KVMVersusVMware(t *testing.T) {
	tests := []struct {
		name       string
		hvType     string
		forced     bool
		wantCalls  []string
		wantWrites bool
	}{
		{name: "kvm pipeline", hvType: "QEMU", wantCalls: []string{"Run"}, wantWrites: true},
		{name: "kvm forced", hvType: "QEMU", forced: true, wantCalls: []string{"Lock", "Unlock"}, wantWrites: true},
		{name: "vmware pipeline", hvType: "VMware vCenter Server", wantCalls: []string{"RunWithoutLock"}},
		{name: "vmware forced", hvType: "VMware vCenter Server", forced: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().
				WithScheme(vmTestScheme(t)).
				WithObjects(azTestHypervisor("host2", "region-1", "az-1")).
				Build()
			runner := &mockRunner{runFunc: func(context.Context, compute.PlacementRequest) (compute.PlacementResult, error) {
				targetHost := "host2"
				return compute.PlacementResult{TargetHost: &targetHost, OrderedHosts: []string{targetHost}}, nil
			}}
			// Without flavor group knowledge, every recorded placement is counted
			// as an error, which is enough to observe that it was recorded.
			placements := crs.NewPlacementCounter()
			api := &httpAPI{
				monitor:      scheduling.NewSchedulerMonitor(),
				scheduler:    runner,
				vmHandler:    &VirtualMachineHandler{Client: fakeClient},
				azResolver:   NewAZResolver(fakeClient),
				crRecorder:   crs.Recorder{Client: fakeClient, PlacementCounter: placements},
				featureGates: FeatureGates{VirtualMachineCreation: true, CommittedResourceTracking: true},
			}

			reqData := novaapi.ExternalSchedulerRequest{
				Hosts:    []novaapi.ExternalSchedulerHost{{ComputeHost: "host1"}, {ComputeHost: "host2"}},
				Weights:  map[string]float64{"host1": 1, "host2": 1},
				Pipeline: "test-pipeline",
			}
			reqData.Spec.Data.InstanceUUID = "vm-1"
			reqData.Spec.Data.Flavor.Data.ExtraSpecs = map[string]string{"capabilities:hypervisor_type": tt.hvType}
			if tt.forced {
				reqData.Spec.Data.ForceHosts = &[]string{"host2"}
			}
			body, err := json.Marshal(reqData)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			w := httptest.NewRecorder()
			api.NovaExternalScheduler(w, httptest.NewRequest(http.MethodPost, "/scheduler/nova/external", bytes.NewReader(body)))

			if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"hosts":["host2"]}` {
				t.Fatalf("status/body = %d/%s, want 200 with hosts [host2]", w.Code, w.Body.String())
			}
			if !slices.Equal(runner.calls, tt.wantCalls) {
				t.Errorf("runner calls = %v, want %v", runner.calls, tt.wantCalls)
			}
			vm := &vmopv1alpha1.VirtualMachine{}
			err = fakeClient.Get(context.Background(), client.ObjectKey{Name: "vm-1"}, vm)
			if tt.wantWrites && (err != nil || vm.Spec.Region != "region-1" || vm.Spec.AZ != "az-1") {
				t.Errorf("vm region/az = %q/%q (err %v), want region-1/az-1", vm.Spec.Region, vm.Spec.AZ, err)
			}
			if !tt.wantWrites && err == nil {
				t.Error("vm resource must not be created")
			}
			if recorded := testutil.CollectAndCount(placements) > 0; recorded != tt.wantWrites {
				t.Errorf("committed resource placement recorded = %v, want %v", recorded, tt.wantWrites)
			}
		})
	}
}
