// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package failoverhost_test

import (
	"context"
	"maps"
	"slices"
	"testing"

	novaapi "github.com/cobaltcore-dev/cortex/api/external/nova"
	"github.com/cobaltcore-dev/cortex/api/scheduling"
	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	knowledge "github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/lib"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/nova"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations/failoverhost"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// A failover target must accept every protected flavor its source hosts accept.
// Exercise the real seeder, path finder, partition builder, and planner against
// Nova's real filters, rather than supplying stubbed placement decisions.
func TestIntegration(t *testing.T) {
	const traitX = "CUSTOM_TRAIT_X"
	tests := []struct {
		name           string
		hypervisors    []*hv1.Hypervisor
		flavors        []knowledge.FlavorInGroup
		ratio          float64
		wantCount      int
		forbidden      []string
		siblingSources bool
	}{
		{
			name: "trait-incompatible host is not reserved as a failover target",
			hypervisors: []*hv1.Hypervisor{
				hvWithTraits("basic-1"), hvWithTraits("basic-2"),
				hvWithTraits("special-1", traitX), hvWithTraits("special-2", traitX),
			},
			flavors: []knowledge.FlavorInGroup{flavor("general", ""), flavor("traitx", traitX)},
			ratio:   0.1,
		},
		{
			name: "homogeneous partition reserves a compatible target",
			hypervisors: []*hv1.Hypervisor{
				hvWithTraits("hv-1"), hvWithTraits("hv-2"), hvWithTraits("hv-3"),
			},
			flavors: []knowledge.FlavorInGroup{flavor("general", "")},
		},
		{
			name: "undersized host is never reserved as a failover target",
			hypervisors: []*hv1.Hypervisor{
				buildHV("large-1", 128, 64), buildHV("large-2", 128, 64), buildHV("small-1", 16, 8),
			},
			flavors:   []knowledge.FlavorInGroup{flavor("general", "")},
			forbidden: []string{"small-1"},
		},
		{
			name: "hosts in different AZs are not merged into one partition",
			hypervisors: []*hv1.Hypervisor{
				hvInAZ("az1-1", "az1"), hvInAZ("az1-2", "az1"),
				hvInAZ("az2-1", "az2"), hvInAZ("az2-2", "az2"),
			},
			flavors:   []knowledge.FlavorInGroup{flavor("general", "")},
			wantCount: 2,
		},
		{
			name: "multi-target partition records sibling reserved hosts as sources",
			hypervisors: []*hv1.Hypervisor{
				hvWithTraits("hv-1"), hvWithTraits("hv-2"), hvWithTraits("hv-3"),
			},
			flavors:        []knowledge.FlavorInGroup{flavor("general", "")},
			ratio:          1,
			wantCount:      2,
			siblingSources: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k8s, scheduler := newEnvironment(t, tt.hypervisors, tt.flavors)
			ratio := tt.ratio
			if ratio == 0 {
				ratio = 1
			}
			generator := failoverhost.NewReservationGenerator(k8s, scheduler,
				failoverhost.PartitioningConfig{Ratio: ratio, Minimum: 1}, nil)
			desired, _, ok := generator.Generate(t.Context())
			if !ok {
				t.Fatal("generation failed")
			}
			if len(desired) == 0 {
				t.Fatal("expected failover host reservations, got none")
			}
			if tt.wantCount != 0 && len(desired) != tt.wantCount {
				t.Fatalf("expected %d reservations, got %d", tt.wantCount, len(desired))
			}
			accepts := acceptingFlavors(t, scheduler, tt.hypervisors, tt.flavors)
			hosts := make(map[string]*hv1.Hypervisor, len(tt.hypervisors))
			for _, hv := range tt.hypervisors {
				hosts[hv.Name] = hv
			}
			targets := make([]string, 0, len(desired))
			for _, res := range desired {
				targets = append(targets, res.Spec.TargetHost)
			}
			for _, res := range desired {
				target := res.Spec.TargetHost
				if slices.Contains(tt.forbidden, target) {
					t.Errorf("host %q must not be reserved as a failover target", target)
				}
				if res.Spec.Type != v1alpha1.ReservationTypeFailoverHost || res.Spec.FailoverHostReservation == nil {
					t.Fatalf("reservation %s is not a failover host reservation", res.Name)
				}
				sources := res.Spec.FailoverHostReservation.SourceHosts
				if len(sources) == 0 {
					t.Fatalf("reservation %s protects no source hosts", res.Name)
				}
				for _, source := range sources {
					if hosts[source] == nil || hosts[target] == nil {
						t.Fatalf("reservation %s references an unknown host", res.Name)
					}
					if hosts[source].Labels[corev1.LabelTopologyZone] != hosts[target].Labels[corev1.LabelTopologyZone] {
						t.Errorf("reservation %s crosses availability zones: %s -> %s", res.Name, source, target)
					}
					for name, capacity := range hosts[source].Status.EffectiveCapacity {
						targetCapacity := hosts[target].Status.EffectiveCapacity[name]
						if targetCapacity.Cmp(capacity) < 0 {
							t.Errorf("target %s has less %s capacity than source %s", target, name, source)
						}
					}
					if len(accepts[source]) == 0 {
						t.Fatalf("source %s accepts no protected flavors", source)
					}
					for name := range accepts[source] {
						if !accepts[target][name] {
							t.Errorf("target %s cannot run flavor %s accepted by source %s", target, name, source)
						}
					}
				}
				if tt.siblingSources {
					for _, sibling := range targets {
						if sibling != target && !slices.Contains(sources, sibling) {
							t.Errorf("target %s does not protect sibling target %s", target, sibling)
						}
					}
				}
			}
		})
	}
}

const probePipeline = "kvm-general-purpose-load-balancing"

func newEnvironment(t *testing.T, hypervisors []*hv1.Hypervisor, flavors []knowledge.FlavorInGroup) (client.Client, *compute.Placement) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add cortex scheme: %v", err)
	}
	if err := hv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add hypervisor scheme: %v", err)
	}
	raw, err := v1alpha1.BoxFeatureList([]knowledge.FlavorGroupFeature{{Name: "group", Flavors: flavors}})
	if err != nil {
		t.Fatalf("box flavor groups: %v", err)
	}
	objects := []client.Object{&v1alpha1.Knowledge{
		ObjectMeta: metav1.ObjectMeta{Name: "flavor-groups"},
		Status: v1alpha1.KnowledgeStatus{
			Raw:        raw,
			Conditions: []metav1.Condition{{Type: v1alpha1.KnowledgeConditionReady, Status: metav1.ConditionTrue}},
		},
	}}
	for _, hv := range hypervisors {
		objects = append(objects, hv)
	}
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	controller := &nova.FilterWeigherPipelineController{
		BasePipelineController: lib.BasePipelineController[lib.FilterWeigherPipeline[compute.PlacementRequest]]{
			Client: k8s, Pipelines: make(map[string]lib.FilterWeigherPipeline[compute.PlacementRequest]),
			PipelineConfigs: make(map[string]v1alpha1.Pipeline),
		},
		Monitor: lib.NewPipelineMonitor(),
	}
	pipeline := v1alpha1.Pipeline{
		ObjectMeta: metav1.ObjectMeta{Name: probePipeline},
		Spec: v1alpha1.PipelineSpec{
			Type: v1alpha1.PipelineTypeFilterWeigher,
			Filters: []v1alpha1.FilterSpec{
				{Name: "filter_correct_az"}, {Name: "filter_has_requested_traits"}, {Name: "filter_has_enough_capacity"},
			},
		},
	}
	result := controller.InitPipeline(t.Context(), pipeline)
	if len(result.FilterErrors) > 0 || len(result.WeigherErrors) > 0 {
		t.Fatalf("initialize pipeline: filters=%v weighers=%v", result.FilterErrors, result.WeigherErrors)
	}
	controller.Pipelines[pipeline.Name] = result.Pipeline
	controller.PipelineConfigs[pipeline.Name] = pipeline
	return k8s, compute.NewPlacement(controller, passthroughGatherer{})
}

// Probe through the public scheduling entrypoint, independently of the path
// finder's private helpers, to verify the generated reservations against Nova.
func acceptingFlavors(t *testing.T, scheduler *compute.Placement, hypervisors []*hv1.Hypervisor, flavors []knowledge.FlavorInGroup) map[string]map[string]bool {
	t.Helper()
	zones := make(map[string]bool)
	hosts := make([]compute.Host, 0, len(hypervisors))
	weights := make(map[string]float64, len(hypervisors))
	for _, hv := range hypervisors {
		zones[hv.Labels[corev1.LabelTopologyZone]] = true
		hosts = append(hosts, compute.Host{ComputeHost: hv.Name})
		weights[hv.Name] = 0
	}
	accepts := make(map[string]map[string]bool)
	for _, f := range flavors {
		for zone := range zones {
			required, forbidden := novaapi.SplitTraits(f.ExtraSpecs)
			req := compute.PlacementRequest{
				Pipeline: probePipeline, Hosts: slices.Clone(hosts), Weights: maps.Clone(weights),
				HypervisorFamily: novaapi.HypervisorFamilyKVM, ImageHypervisorType: novaapi.ImageHypervisorTypeKVM,
				Intent: novaapi.EvacuateIntent, NumInstances: 1, AvailabilityZone: zone,
				RequiredTraits: required, ForbiddenTraits: forbidden,
				RequestedCapabilities: novaapi.HypervisorTypeCapability(f.ExtraSpecs, false),
				InstanceCapacity:      novaapi.CapacityFromVCPUsMemoryMB(f.VCPUs, f.MemoryMB),
				Options: scheduling.Options{
					ReadOnly: true, SkipInflight: true, SkipCommittedResourceTracking: true, AssumeEmptyHosts: true,
				},
			}
			result, err := scheduler.Run(t.Context(), req, nil, nil)
			if err != nil {
				t.Fatalf("probe flavor %s in zone %s: %v", f.Name, zone, err)
			}
			for _, host := range result.OrderedHosts {
				if accepts[host] == nil {
					accepts[host] = make(map[string]bool)
				}
				accepts[host][f.Name] = true
			}
		}
	}
	return accepts
}

type passthroughGatherer struct{}

func (passthroughGatherer) MutateWithAllCandidates(context.Context, *compute.PlacementRequest) error {
	return nil
}

func buildHV(name string, memoryGi, cpu int64) *hv1.Hypervisor {
	capacity := map[hv1.ResourceName]resource.Quantity{
		hv1.ResourceMemory: *resource.NewQuantity(memoryGi*1024*1024*1024, resource.BinarySI),
		hv1.ResourceCPU:    *resource.NewQuantity(cpu, resource.DecimalSI),
	}
	return &hv1.Hypervisor{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelTopologyZone: "az1"}},
		Status:     hv1.HypervisorStatus{Capacity: capacity, EffectiveCapacity: capacity},
	}
}

func hvWithTraits(name string, traits ...string) *hv1.Hypervisor {
	hv := buildHV(name, 64, 32)
	hv.Status.Traits = traits
	return hv
}

func hvInAZ(name, zone string) *hv1.Hypervisor {
	hv := buildHV(name, 64, 32)
	hv.Labels[corev1.LabelTopologyZone] = zone
	return hv
}

func flavor(name, trait string) knowledge.FlavorInGroup {
	extra := map[string]string{"capabilities:hypervisor_type": "ch"}
	if trait != "" {
		extra["trait:"+trait] = "required"
	}
	return knowledge.FlavorInGroup{Name: name, VCPUs: 1, MemoryMB: 1024, ExtraSpecs: extra}
}
