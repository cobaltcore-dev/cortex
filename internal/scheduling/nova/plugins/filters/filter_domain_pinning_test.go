// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package filters

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/cobaltcore-dev/cortex/api/external/nova"
	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/compute"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
)

type domainPinningTestCase struct {
	name string
	opts FilterDomainPinningStepOpts
	// Hypervisor CRDs in the cluster, mapping name to labels.
	hypervisors map[string]map[string]string
	// Hosts offered in the request.
	hosts         []string
	domain        string
	intent        v1alpha1.SchedulingIntent
	expectedHosts []string
}

func groupLabels(group string) map[string]string {
	return map[string]string{defaultDomainPinningGroupLabel: group}
}

func runDomainPinningTestCase(t *testing.T, tt domainPinningTestCase) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := hv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add hv1 scheme: %v", err)
	}
	objects := make([]client.Object, 0, len(tt.hypervisors))
	for name, labels := range tt.hypervisors {
		objects = append(objects, &hv1.Hypervisor{ObjectMeta: v1.ObjectMeta{Name: name, Labels: labels}})
	}
	if err := tt.opts.Validate(); err != nil {
		t.Fatalf("invalid test options: %v", err)
	}
	step := &FilterDomainPinningStep{}
	step.Options = tt.opts
	step.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()

	hosts := make([]compute.Host, 0, len(tt.hosts))
	for _, h := range tt.hosts {
		hosts = append(hosts, compute.Host{ComputeHost: h})
	}
	request := compute.PlacementRequest{Intent: tt.intent, DomainName: tt.domain, Hosts: hosts}

	result, err := step.Run(logr.Discard(), request)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Activations) != len(tt.expectedHosts) {
		t.Fatalf("expected %d hosts %v, got %d %v", len(tt.expectedHosts), tt.expectedHosts, len(result.Activations), result.Activations)
	}
	for _, host := range tt.expectedHosts {
		if _, ok := result.Activations[host]; !ok {
			t.Errorf("expected host %s to be present", host)
		}
	}
}

func TestFilterDomainPinningStep_DomainGroups(t *testing.T) {
	// Default topology used by most cases.
	hvs := map[string]map[string]string{
		"host1":           groupLabels("pool-a"),
		"host2":           groupLabels("pool-a"),
		"host3":           groupLabels("pool-b"),
		"host4":           groupLabels("pool-general"),
		"host-unlabelled": nil,
		// host-no-crd is offered in requests but has no Hypervisor CRD.
	}
	allHosts := []string{"host1", "host2", "host3", "host4", "host-unlabelled", "host-no-crd"}
	pinA := FilterDomainPinningStepOpts{DomainGroups: map[string][]string{"ext-pinned-a": {"pool-a"}}}

	tests := []domainPinningTestCase{
		{
			name:          "Pinned domain keeps only hosts in its pool",
			opts:          pinA,
			hypervisors:   hvs,
			hosts:         allHosts,
			domain:        "ext-pinned-a",
			expectedHosts: []string{"host1", "host2"},
		},
		{
			name:          "Pinned domain with multiple pools keeps hosts of all its pools",
			opts:          FilterDomainPinningStepOpts{DomainGroups: map[string][]string{"ext-pinned-ab": {"pool-a", "pool-b"}}},
			hypervisors:   hvs,
			hosts:         allHosts,
			domain:        "ext-pinned-ab",
			expectedHosts: []string{"host1", "host2", "host3"},
		},
		{
			name:          "Other domain is kept off all pinned pools",
			opts:          FilterDomainPinningStepOpts{DomainGroups: map[string][]string{"ext-pinned-a": {"pool-a"}, "ext-pinned-b": {"pool-b"}}},
			hypervisors:   hvs,
			hosts:         allHosts,
			domain:        "ext-other",
			expectedHosts: []string{"host4", "host-unlabelled", "host-no-crd"},
		},
		{
			name:          "Pinned domain whose pool is not present gets no host (fail closed)",
			opts:          FilterDomainPinningStepOpts{DomainGroups: map[string][]string{"ext-pinned-gone": {"pool-missing"}}},
			hypervisors:   hvs,
			hosts:         allHosts,
			domain:        "ext-pinned-gone",
			expectedHosts: []string{},
		},
		{
			name:          "Pinned domain keeps only the offered subset of its pool",
			opts:          pinA,
			hypervisors:   hvs,
			hosts:         []string{"host2", "host4"},
			domain:        "ext-pinned-a",
			expectedHosts: []string{"host2"},
		},
		{
			name:          "Pinned domain gets no host when none of its pool is offered",
			opts:          pinA,
			hypervisors:   hvs,
			hosts:         []string{"host3", "host4", "host-unlabelled", "host-no-crd"},
			domain:        "ext-pinned-a",
			expectedHosts: []string{},
		},
		{
			name:          "Pinned domain gets no host when no hypervisor CRDs exist",
			opts:          pinA,
			hypervisors:   nil,
			hosts:         allHosts,
			domain:        "ext-pinned-a",
			expectedHosts: []string{},
		},
		{
			name: "Shared pool is usable by every owner",
			opts: FilterDomainPinningStepOpts{DomainGroups: map[string][]string{
				"ext-pinned-a": {"pool-a", "pool-b"},
				"ext-pinned-b": {"pool-b"},
			}},
			hypervisors:   hvs,
			hosts:         allHosts,
			domain:        "ext-pinned-b",
			expectedHosts: []string{"host3"},
		},
		{
			name: "Custom group label is used instead of the default",
			opts: FilterDomainPinningStepOpts{
				GroupLabel:   "worker.gardener.cloud/pool",
				DomainGroups: map[string][]string{"ext-pinned-a": {"pool-a"}},
			},
			hypervisors: map[string]map[string]string{
				"host1": {"worker.gardener.cloud/pool": "pool-a"},
				// host2 only carries the default label, which must be ignored.
				"host2": groupLabels("pool-a"),
			},
			hosts:         []string{"host1", "host2"},
			domain:        "ext-pinned-a",
			expectedHosts: []string{"host1"},
		},
		{
			name: "Custom group label: other domain ignores the default label",
			opts: FilterDomainPinningStepOpts{
				GroupLabel:   "worker.gardener.cloud/pool",
				DomainGroups: map[string][]string{"ext-pinned-a": {"pool-a"}},
			},
			hypervisors: map[string]map[string]string{
				"host1": {"worker.gardener.cloud/pool": "pool-a"},
				"host2": groupLabels("pool-a"),
			},
			hosts:         []string{"host1", "host2"},
			domain:        "ext-other",
			expectedHosts: []string{"host2"},
		},
		{
			name:          "Failover reservation for pinned domain is confined to its pool",
			opts:          pinA,
			hypervisors:   hvs,
			hosts:         allHosts,
			domain:        "ext-pinned-a",
			intent:        api.ReserveForFailoverIntent,
			expectedHosts: []string{"host1", "host2"},
		},
		{
			name:          "Capacity probe skips pinning and keeps all hosts",
			opts:          pinA,
			hypervisors:   hvs,
			hosts:         allHosts,
			intent:        api.CapacityProbeIntent,
			expectedHosts: allHosts,
		},
		{
			name:          "Empty mapping is a noop",
			opts:          FilterDomainPinningStepOpts{DomainGroups: map[string][]string{}},
			hypervisors:   hvs,
			hosts:         allHosts,
			domain:        "ext-pinned-a",
			expectedHosts: allHosts,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runDomainPinningTestCase(t, tt)
		})
	}
}

func TestFilterDomainPinningStep_DomainHypervisors(t *testing.T) {
	allHosts := []string{"host1", "host2", "host3", "host4"}
	pinA := FilterDomainPinningStepOpts{DomainHypervisors: map[string][]string{"ext-pinned-a": {"host1", "host2"}}}

	tests := []domainPinningTestCase{
		{
			name:          "Pinned domain keeps only its hypervisors",
			opts:          pinA,
			hosts:         allHosts,
			domain:        "ext-pinned-a",
			expectedHosts: []string{"host1", "host2"},
		},
		{
			name:          "Other domain is kept off all pinned hypervisors",
			opts:          FilterDomainPinningStepOpts{DomainHypervisors: map[string][]string{"ext-pinned-a": {"host1", "host2"}, "ext-pinned-b": {"host3"}}},
			hosts:         allHosts,
			domain:        "ext-other",
			expectedHosts: []string{"host4"},
		},
		{
			name:          "Pinned domain keeps only the offered subset of its hypervisors",
			opts:          pinA,
			hosts:         []string{"host2", "host4"},
			domain:        "ext-pinned-a",
			expectedHosts: []string{"host2"},
		},
		{
			name:          "Pinned domain gets no host when none of its hypervisors are offered",
			opts:          pinA,
			hosts:         []string{"host3", "host4"},
			domain:        "ext-pinned-a",
			expectedHosts: []string{},
		},
		{
			name: "Shared hypervisor is usable by every owner",
			opts: FilterDomainPinningStepOpts{DomainHypervisors: map[string][]string{
				"ext-pinned-a": {"host1", "host3"},
				"ext-pinned-b": {"host2", "host3"},
			}},
			hosts:         allHosts,
			domain:        "ext-pinned-b",
			expectedHosts: []string{"host2", "host3"},
		},
		{
			name:          "Pool labels are ignored when pinning by hostname",
			opts:          pinA,
			hypervisors:   map[string]map[string]string{"host1": groupLabels("pool-x"), "host3": groupLabels("pool-x")},
			hosts:         allHosts,
			domain:        "ext-pinned-a",
			expectedHosts: []string{"host1", "host2"},
		},
		{
			name:          "Failover reservation for pinned domain is confined to its hypervisors",
			opts:          pinA,
			hosts:         allHosts,
			domain:        "ext-pinned-a",
			intent:        api.ReserveForFailoverIntent,
			expectedHosts: []string{"host1", "host2"},
		},
		{
			name:          "Capacity probe skips pinning and keeps all hosts",
			opts:          pinA,
			hosts:         allHosts,
			intent:        api.CapacityProbeIntent,
			expectedHosts: allHosts,
		},
		{
			name:          "Empty mapping is a noop",
			opts:          FilterDomainPinningStepOpts{DomainHypervisors: map[string][]string{}},
			hosts:         allHosts,
			domain:        "ext-pinned-a",
			expectedHosts: allHosts,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runDomainPinningTestCase(t, tt)
		})
	}
}

func TestFilterDomainPinningStep_ListError(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := hv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add hv1 scheme: %v", err)
	}
	step := &FilterDomainPinningStep{}
	step.Options = FilterDomainPinningStepOpts{DomainGroups: map[string][]string{"ext-a": {"pool-a"}}}
	step.Client = fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				return context.Canceled
			},
		}).
		Build()
	request := compute.PlacementRequest{DomainName: "ext-a", Hosts: []compute.Host{{ComputeHost: "host1"}}}
	if _, err := step.Run(logr.Discard(), request); err == nil {
		t.Errorf("expected error when client fails, got none")
	}
}

func TestFilterDomainPinningStepOpts_Validate(t *testing.T) {
	tests := []struct {
		name        string
		opts        FilterDomainPinningStepOpts
		expectError bool
	}{
		{
			name:        "Valid group mapping",
			opts:        FilterDomainPinningStepOpts{DomainGroups: map[string][]string{"ext-a": {"pool-a"}}},
			expectError: false,
		},
		{
			name:        "Valid group mapping with custom label",
			opts:        FilterDomainPinningStepOpts{GroupLabel: "worker.gardener.cloud/pool", DomainGroups: map[string][]string{"ext-a": {"pool-a"}}},
			expectError: false,
		},
		{
			name:        "Valid deprecated host mapping",
			opts:        FilterDomainPinningStepOpts{DomainHypervisors: map[string][]string{"ext-a": {"host1"}}},
			expectError: false,
		},
		{
			name:        "Empty mappings are allowed (noop)",
			opts:        FilterDomainPinningStepOpts{DomainGroups: map[string][]string{}, DomainHypervisors: map[string][]string{}},
			expectError: false,
		},
		{
			name: "Both domainGroups and domainHypervisors set",
			opts: FilterDomainPinningStepOpts{
				DomainGroups:      map[string][]string{"ext-a": {"pool-a"}},
				DomainHypervisors: map[string][]string{"ext-b": {"host1"}},
			},
			expectError: true,
		},
		{
			name:        "Empty group list for a domain",
			opts:        FilterDomainPinningStepOpts{DomainGroups: map[string][]string{"ext-a": {}}},
			expectError: true,
		},
		{
			name:        "Empty group name for a domain",
			opts:        FilterDomainPinningStepOpts{DomainGroups: map[string][]string{"ext-a": {""}}},
			expectError: true,
		},
		{
			name:        "Empty deprecated host list for a domain",
			opts:        FilterDomainPinningStepOpts{DomainHypervisors: map[string][]string{"ext-a": {}}},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.opts.Validate()
			if tt.expectError && err == nil {
				t.Errorf("expected validation error but got none")
			}
			if !tt.expectError && err != nil {
				t.Errorf("expected no validation error but got: %v", err)
			}
		})
	}
}
