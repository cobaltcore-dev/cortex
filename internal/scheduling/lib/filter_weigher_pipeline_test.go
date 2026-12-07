// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package lib

import (
	"context"
	"maps"
	"math"
	"slices"
	"testing"

	"github.com/cobaltcore-dev/cortex/api/scheduling"
	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Mock pipeline type for testing
type mockPipeline struct {
	name string
}

func TestPipeline_Run(t *testing.T) {
	// Create an instance of the pipeline with a mock step
	pipeline := &filterWeigherPipeline[mockFilterWeigherPipelineRequest]{
		filters: map[string]Filter[mockFilterWeigherPipelineRequest]{
			"mock_filter": &mockFilter[mockFilterWeigherPipelineRequest]{
				RunFunc: func(traceLog logr.Logger, request mockFilterWeigherPipelineRequest) (*FilterWeigherPipelineStepResult, error) {
					// Filter out host3
					return &FilterWeigherPipelineStepResult{
						Activations: map[string]float64{
							"host1": 0.0,
							"host2": 0.0,
						},
					}, nil
				},
			},
		},
		filtersOrder: []string{"mock_filter"},
		weighers: map[string]Weigher[mockFilterWeigherPipelineRequest]{
			"mock_weigher": &mockWeigher[mockFilterWeigherPipelineRequest]{
				RunFunc: func(traceLog logr.Logger, request mockFilterWeigherPipelineRequest) (*FilterWeigherPipelineStepResult, error) {
					// Assign weights to hosts
					activations := map[string]float64{
						"host1": 0.5,
						"host2": 1.0,
						"host3": -0.5,
					}
					return &FilterWeigherPipelineStepResult{
						Activations: activations,
					}, nil
				},
			},
		},
		weighersOrder: []string{"mock_weigher"},
	}

	tests := []struct {
		name           string
		request        mockFilterWeigherPipelineRequest
		expectedResult []string
	}{
		{
			name: "Single step pipeline",
			request: mockFilterWeigherPipelineRequest{
				Hosts:   []string{"host1", "host2", "host3"},
				Weights: map[string]float64{"host1": 0.0, "host2": 0.0, "host3": 0.0},
			},
			expectedResult: []string{"host2", "host1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := pipeline.Run(tt.request)
			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if len(result.OrderedHosts) != len(tt.expectedResult) {
				t.Fatalf("expected %d results, got %d", len(tt.expectedResult), len(result.OrderedHosts))
			}
			for i, host := range tt.expectedResult {
				if result.OrderedHosts[i] != host {
					t.Errorf("expected host %s at position %d, got %s", host, i, result.OrderedHosts[i])
				}
			}
		})
	}
}

func TestPipeline_Run_NoWeighers_PreservesInputOrdering(t *testing.T) {
	// With no weighers configured, the tanh normalization would saturate
	// large input weights to ~1.0 and destroy the requester's ordering. The
	// pipeline must skip normalization in that case so the original ordering
	// flows through to the sort.
	pipeline := &filterWeigherPipeline[mockFilterWeigherPipelineRequest]{}

	request := mockFilterWeigherPipelineRequest{
		Hosts: []string{"host1", "host2", "host3"},
		Weights: map[string]float64{
			"host1": 50.0,
			"host2": 55.0,
			"host3": 60.0,
		},
	}

	// Run many times to surface any non-determinism from map iteration order.
	expected := []string{"host3", "host2", "host1"}
	for i := range 50 {
		result, err := pipeline.Run(request)
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if len(result.OrderedHosts) != len(expected) {
			t.Fatalf("expected %d results, got %d", len(expected), len(result.OrderedHosts))
		}
		for j, host := range expected {
			if result.OrderedHosts[j] != host {
				t.Fatalf("iter %d: expected host %s at position %d, got %s (order=%v)",
					i, host, j, result.OrderedHosts[j], result.OrderedHosts)
			}
		}
	}
}

func TestPipeline_NormalizeNovaWeights(t *testing.T) {
	p := &filterWeigherPipeline[mockFilterWeigherPipelineRequest]{}

	tests := []struct {
		name     string
		weights  map[string]float64
		expected map[string]float64
	}{
		{
			name: "Normalize weights",
			weights: map[string]float64{
				"host1": 1000.0,
				"host2": -1000.0,
				"host3": 0.0,
			},
			expected: map[string]float64{
				"host1": 1.0,
				"host2": -1.0,
				"host3": 0.0,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := p.normalizeInputWeights(tt.weights)
			for host, weight := range tt.expected {
				if result[host] != weight {
					t.Errorf("expected weight %f for host %s, got %f", weight, host, result[host])
				}
			}
		})
	}
}

func TestPipeline_ApplyStepWeights(t *testing.T) {
	p := &filterWeigherPipeline[mockFilterWeigherPipelineRequest]{
		weighers:      map[string]Weigher[mockFilterWeigherPipelineRequest]{},
		weighersOrder: []string{"step1", "step2"},
	}

	tests := []struct {
		name           string
		stepWeights    map[string]map[string]float64
		inWeights      map[string]float64
		expectedResult map[string]float64
	}{
		{
			name: "Apply step weights",
			stepWeights: map[string]map[string]float64{
				"step1": {"host1": 0.5, "host2": 0.2},
				"step2": {"host1": 0.3, "host2": 0.4},
			},
			inWeights: map[string]float64{
				"host1": 1.0,
				"host2": 1.0,
			},
			expectedResult: map[string]float64{
				"host1": 1.0 + math.Tanh(0.5) + math.Tanh(0.3),
				"host2": 1.0 + math.Tanh(0.2) + math.Tanh(0.4),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := p.applyWeights(logr.Discard(), tt.stepWeights, tt.inWeights)
			for host, weight := range tt.expectedResult {
				if result[host] != weight {
					t.Errorf("expected weight %f for host %s, got %f", weight, host, result[host])
				}
			}
		})
	}
}

func TestPipeline_SortHostsByWeights(t *testing.T) {
	p := &filterWeigherPipeline[mockFilterWeigherPipelineRequest]{}

	tests := []struct {
		name     string
		weights  map[string]float64
		expected []string
	}{
		{
			name: "Sort hosts by weights",
			weights: map[string]float64{
				"host1": 0.5,
				"host2": 1.0,
				"host3": 0.2,
			},
			expected: []string{"host2", "host1", "host3"},
		},
		{
			name:     "empty weights returns empty non-nil slice",
			weights:  map[string]float64{},
			expected: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := p.sortHostsByWeights(tt.weights)
			if result == nil {
				t.Fatalf("expected non-nil slice, got nil")
			}
			if len(result) != len(tt.expected) {
				t.Fatalf("expected %d hosts, got %d", len(tt.expected), len(result))
			}
			for i, host := range tt.expected {
				if result[i] != host {
					t.Errorf("expected host %s at position %d, got %s", host, i, result[i])
				}
			}
		})
	}
}

func TestPipeline_RunFilters(t *testing.T) {
	mockStep := &mockFilter[mockFilterWeigherPipelineRequest]{
		RunFunc: func(traceLog logr.Logger, request mockFilterWeigherPipelineRequest) (*FilterWeigherPipelineStepResult, error) {
			// Filter out host3
			return &FilterWeigherPipelineStepResult{
				Activations: map[string]float64{
					"host1": 0.0,
					"host2": 0.0,
				},
			}, nil
		},
	}
	p := &filterWeigherPipeline[mockFilterWeigherPipelineRequest]{
		filtersOrder: []string{
			"mock_filter",
		},
		filters: map[string]Filter[mockFilterWeigherPipelineRequest]{
			"mock_filter": mockStep,
		},
	}

	request := mockFilterWeigherPipelineRequest{
		Hosts:   []string{"host1", "host2"},
		Weights: map[string]float64{"host1": 0.0, "host2": 0.0, "host3": 0.0},
	}

	req, _ := p.runFilters(logr.Discard(), request)
	if len(req.Hosts) != 2 {
		t.Fatalf("expected 2 step results, got %d", len(req.Hosts))
	}
}

func TestInitNewFilterWeigherPipeline_Success(t *testing.T) {
	scheme := runtime.NewScheme()
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()

	supportedFilters := map[string]func() Filter[mockFilterWeigherPipelineRequest]{
		"test-filter": func() Filter[mockFilterWeigherPipelineRequest] {
			return &mockFilter[mockFilterWeigherPipelineRequest]{
				InitFunc: func(ctx context.Context, c client.Client, step v1alpha1.FilterSpec) error {
					return nil
				},
			}
		},
	}

	supportedWeighers := map[string]func() Weigher[mockFilterWeigherPipelineRequest]{
		"test-weigher": func() Weigher[mockFilterWeigherPipelineRequest] {
			return &mockWeigher[mockFilterWeigherPipelineRequest]{
				InitFunc: func(ctx context.Context, c client.Client, step v1alpha1.WeigherSpec) error {
					return nil
				},
			}
		},
	}

	confedFilters := []v1alpha1.FilterSpec{
		{
			Name:   "test-filter",
			Params: nil,
		},
	}

	confedWeighers := []v1alpha1.WeigherSpec{
		{
			Name:   "test-weigher",
			Params: nil,
		},
	}

	monitor := FilterWeigherPipelineMonitor{
		PipelineName: "test-pipeline",
	}

	result := InitNewFilterWeigherPipeline(
		t.Context(),
		cl,
		"test-pipeline",
		supportedFilters,
		confedFilters,
		supportedWeighers,
		confedWeighers,
		monitor,
	)

	if len(result.FilterErrors) != 0 {
		t.Fatalf("expected no filter error, got %v", result.FilterErrors)
	}
	if len(result.WeigherErrors) != 0 {
		t.Fatalf("expected no weigher error, got %v", result.WeigherErrors)
	}
	if result.Pipeline == nil {
		t.Fatal("expected pipeline, got nil")
	}
}

func TestInitNewFilterWeigherPipeline_UnsupportedFilter(t *testing.T) {
	scheme := runtime.NewScheme()
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()

	supportedFilters := map[string]func() Filter[mockFilterWeigherPipelineRequest]{}
	supportedWeighers := map[string]func() Weigher[mockFilterWeigherPipelineRequest]{}

	confedFilters := []v1alpha1.FilterSpec{
		{
			Name:   "unsupported-filter",
			Params: nil,
		},
	}

	monitor := FilterWeigherPipelineMonitor{
		PipelineName: "test-pipeline",
	}

	result := InitNewFilterWeigherPipeline(
		t.Context(),
		cl,
		"test-pipeline",
		supportedFilters,
		confedFilters,
		supportedWeighers,
		nil,
		monitor,
	)

	if len(result.UnknownFilters) != 1 || result.UnknownFilters[0] != "unsupported-filter" {
		t.Fatalf("expected unknown filter 'unsupported-filter', got %v", result.UnknownFilters)
	}
}

func TestInitNewFilterWeigherPipeline_UnsupportedWeigher(t *testing.T) {
	scheme := runtime.NewScheme()
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()

	supportedFilters := map[string]func() Filter[mockFilterWeigherPipelineRequest]{}
	supportedWeighers := map[string]func() Weigher[mockFilterWeigherPipelineRequest]{}

	confedWeighers := []v1alpha1.WeigherSpec{
		{
			Name:   "unsupported-weigher",
			Params: nil,
		},
	}

	monitor := FilterWeigherPipelineMonitor{
		PipelineName: "test-pipeline",
	}

	result := InitNewFilterWeigherPipeline(
		t.Context(),
		cl,
		"test-pipeline",
		supportedFilters,
		nil,
		supportedWeighers,
		confedWeighers,
		monitor,
	)

	if len(result.UnknownWeighers) != 1 || result.UnknownWeighers[0] != "unsupported-weigher" {
		t.Fatalf("expected unknown weigher 'unsupported-weigher', got %v", result.UnknownWeighers)
	}
}

func TestFilterWeigherPipelineMonitor_SubPipeline(t *testing.T) {
	monitor := NewPipelineMonitor()

	subPipeline := monitor.SubPipeline("test-sub-pipeline")

	if subPipeline.PipelineName != "test-sub-pipeline" {
		t.Errorf("expected pipeline name 'test-sub-pipeline', got '%s'", subPipeline.PipelineName)
	}
	// Verify that the original monitor is not modified
	if monitor.PipelineName == "test-sub-pipeline" {
		t.Error("original monitor should not be modified")
	}
}

func TestPipeline_MaxCandidates(t *testing.T) {
	// Pipeline that passes all 4 hosts with descending weights.
	pipeline := &filterWeigherPipeline[mockFilterWeigherPipelineRequest]{
		filters:       map[string]Filter[mockFilterWeigherPipelineRequest]{},
		filtersOrder:  []string{},
		weighersOrder: []string{},
		weighers:      map[string]Weigher[mockFilterWeigherPipelineRequest]{},
	}
	request := mockFilterWeigherPipelineRequest{
		Hosts:   []string{"host1", "host2", "host3", "host4"},
		Weights: map[string]float64{"host1": 4.0, "host2": 3.0, "host3": 2.0, "host4": 1.0},
	}

	tests := []struct {
		name          string
		maxCandidates int
		wantLen       int
		wantFirst     string
		wantHosts     []string // nil means don't check exact set
	}{
		{"no limit", 0, 4, "host1", nil},
		{"limit to 2", 2, 2, "host1", []string{"host1", "host2"}},
		{"limit to 1", 1, 1, "host1", []string{"host1"}},
		{"limit larger than hosts", 10, 4, "host1", nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := request
			req.Options = scheduling.Options{MaxCandidates: tt.maxCandidates}
			result, err := pipeline.Run(req)
			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if len(result.OrderedHosts) != tt.wantLen {
				t.Errorf("expected %d hosts, got %d: %v", tt.wantLen, len(result.OrderedHosts), result.OrderedHosts)
			}
			if len(result.OrderedHosts) > 0 && result.OrderedHosts[0] != tt.wantFirst {
				t.Errorf("expected first host %s, got %s", tt.wantFirst, result.OrderedHosts[0])
			}
			if tt.wantHosts != nil {
				if !slices.Equal(result.OrderedHosts, tt.wantHosts) {
					t.Errorf("expected hosts %v (highest ranked kept, lowest trimmed), got %v", tt.wantHosts, result.OrderedHosts)
				}
			}
			if tt.maxCandidates > 0 && len(result.OrderedHosts) <= tt.maxCandidates {
				// AggregatedOutWeights must only contain returned hosts.
				for host := range result.AggregatedOutWeights {
					if !slices.Contains(result.OrderedHosts, host) {
						t.Errorf("AggregatedOutWeights contains trimmed host %s", host)
					}
				}
			}
		})
	}
}

func TestFilterRemovals(t *testing.T) {
	filterNames := map[string]struct{}{"filter-a": {}, "filter-b": {}}
	tests := []struct {
		name        string
		hostsIn     []string
		stepResults []StepResult
		want        map[string][]string
	}{
		{
			name:        "no filters remove anything",
			hostsIn:     []string{"host1", "host2"},
			stepResults: []StepResult{{StepName: "filter-a", Activations: map[string]float64{"host1": 0, "host2": 0}}},
			want:        map[string][]string{},
		},
		{
			name:    "filters remove distinct hosts and weigher drops nothing",
			hostsIn: []string{"host1", "host2", "host3", "host4"},
			stepResults: []StepResult{
				{StepName: "filter-a", Activations: map[string]float64{"host1": 0, "host2": 0, "host3": 0}}, // drops host4
				{StepName: "filter-b", Activations: map[string]float64{"host1": 0, "host3": 0}},             // drops host2
				{StepName: "weigher-x", Activations: map[string]float64{"host1": 1, "host3": 1}},            // not a filter
			},
			want: map[string][]string{"filter-a": {"host4"}, "filter-b": {"host2"}},
		},
		{
			name:    "single filter removes multiple hosts, result is sorted",
			hostsIn: []string{"host1", "host2", "host3"},
			stepResults: []StepResult{
				{StepName: "filter-a", Activations: map[string]float64{"host2": 0}}, // drops host1, host3
			},
			want: map[string][]string{"filter-a": {"host1", "host3"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := filterRemovals(tt.hostsIn, tt.stepResults, filterNames)
			if !maps.EqualFunc(got, tt.want, slices.Equal) {
				t.Errorf("filterRemovals() = %v, want %v", got, tt.want)
			}
		})
	}
}
