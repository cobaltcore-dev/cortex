// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package capacity

import (
	"testing"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	knowledge "github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func mem(s string) resource.Quantity { return resource.MustParse(s) }

// testGroup builds a single-flavor group fixture.
func testGroup(name, flavor string, memMiB, vcpus uint64) map[string]knowledge.FlavorGroupFeature {
	return map[string]knowledge.FlavorGroupFeature{
		name: {Name: name, Flavors: []knowledge.FlavorInGroup{{Name: flavor, MemoryMB: memMiB, VCPUs: vcpus}}},
	}
}

func TestAvailableByHost_SubtractsOnlyFailoverSlots(t *testing.T) {
	hvByName := map[string]hv1.Hypervisor{
		"h1": {Status: hv1.HypervisorStatus{EffectiveCapacity: map[hv1.ResourceName]resource.Quantity{
			hv1.ResourceMemory: mem("100Gi"), hv1.ResourceCPU: mem("100"),
		}}},
	}
	reservationList := []v1alpha1.Reservation{
		{ // Failover slot — subtracted
			Spec:   v1alpha1.ReservationSpec{Type: v1alpha1.ReservationTypeFailover, FailoverReservation: &v1alpha1.FailoverReservationSpec{ResourceGroup: "g"}, Resources: map[hv1.ResourceName]resource.Quantity{hv1.ResourceMemory: mem("10Gi"), hv1.ResourceCPU: mem("10")}},
			Status: v1alpha1.ReservationStatus{Host: "h1"},
		},
		{ // FailoverHost — IGNORED by reporting
			Spec:   v1alpha1.ReservationSpec{Type: v1alpha1.ReservationTypeFailoverHost, Resources: map[hv1.ResourceName]resource.Quantity{hv1.ResourceMemory: mem("50Gi"), hv1.ResourceCPU: mem("50")}},
			Status: v1alpha1.ReservationStatus{Host: "h1"},
		},
		{ // Committed — NOT failover, stays in capacity
			Spec:   v1alpha1.ReservationSpec{Type: v1alpha1.ReservationTypeCommittedResource, CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{ResourceGroup: "g"}, Resources: map[hv1.ResourceName]resource.Quantity{hv1.ResourceMemory: mem("20Gi"), hv1.ResourceCPU: mem("20")}},
			Status: v1alpha1.ReservationStatus{Host: "h1"},
		},
	}
	got := availableByHost(hvByName, reservationList)
	if got["h1"].Remaining[ResourceMemory] != 90*GiB {
		t.Errorf("memory = %d, want %d (100Gi − 10Gi failover only)", got["h1"].Remaining[ResourceMemory], int64(90*GiB))
	}
	if got["h1"].Remaining[ResourceCores] != 90 {
		t.Errorf("cores = %d, want 90", got["h1"].Remaining[ResourceCores])
	}
}

func TestRunningByGroupHost(t *testing.T) {
	groups := testGroup("g", "f", 2048, 2) // 2 GiB, 2 vCPU
	vms := []reservations.VM{
		{FlavorName: "f", CurrentHypervisor: "h1"},
		{FlavorName: "f", CurrentHypervisor: "h1"},
		{FlavorName: "f", CurrentHypervisor: "h2"},
		{FlavorName: "unknown", CurrentHypervisor: "h1"}, // not in any group → ignored
	}
	got := runningByGroupHost(vms, groups)
	if got["g"]["h1"][ResourceMemory] != 4*GiB || got["g"]["h1"][ResourceCores] != 4 {
		t.Errorf("h1 = %v, want {mem:4Gi, cores:4}", got["g"]["h1"])
	}
	if got["g"]["h2"][ResourceMemory] != 2*GiB || got["g"]["h2"][ResourceCores] != 2 {
		t.Errorf("h2 = %v, want {mem:2Gi, cores:2}", got["g"]["h2"])
	}
}

func TestCommittedUnusedByGroupHost(t *testing.T) {
	groups := testGroup("g", "f", 2048, 2)
	committed := func(alloc map[hv1.ResourceName]resource.Quantity) v1alpha1.Reservation {
		r := v1alpha1.Reservation{
			Spec: v1alpha1.ReservationSpec{
				Type:                         v1alpha1.ReservationTypeCommittedResource,
				TargetHost:                   "h1",
				CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{ResourceGroup: "g"},
				Resources:                    map[hv1.ResourceName]resource.Quantity{hv1.ResourceMemory: mem("10Gi"), hv1.ResourceCPU: mem("10")},
			},
			Status: v1alpha1.ReservationStatus{Host: "h1", CommittedResourceReservation: &v1alpha1.CommittedResourceReservationStatus{}},
		}
		if alloc != nil {
			r.Status.CommittedResourceReservation.Allocation = map[string]v1alpha1.CommittedResourceAllocation{"vm1": {Resources: alloc}}
		}
		return r
	}
	tests := []struct {
		name      string
		alloc     map[hv1.ResourceName]resource.Quantity
		wantMem   int64
		wantCores int64
	}{
		{name: "unused: full slot blocked", alloc: nil, wantMem: 10 * GiB, wantCores: 10},
		{name: "partial: unfilled remainder", alloc: map[hv1.ResourceName]resource.Quantity{hv1.ResourceMemory: mem("4Gi"), hv1.ResourceCPU: mem("4")}, wantMem: 6 * GiB, wantCores: 6},
		{name: "fully used: nothing blocked", alloc: map[hv1.ResourceName]resource.Quantity{hv1.ResourceMemory: mem("10Gi"), hv1.ResourceCPU: mem("10")}, wantMem: 0, wantCores: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := committedUnusedByGroupHost([]v1alpha1.Reservation{committed(tc.alloc)}, groups)
			if got["g"]["h1"][ResourceMemory] != tc.wantMem {
				t.Errorf("memory = %d, want %d", got["g"]["h1"][ResourceMemory], tc.wantMem)
			}
			if got["g"]["h1"][ResourceCores] != tc.wantCores {
				t.Errorf("cores = %d, want %d", got["g"]["h1"][ResourceCores], tc.wantCores)
			}
		})
	}
}

// TestOccupiedMerge checks that running and committed-unused merge into one occupied map
// without double-counting across the two sources.
func TestOccupiedMerge(t *testing.T) {
	running := map[string]map[string]map[string]int64{"g": {"h1": {ResourceMemory: 2 * GiB, ResourceCores: 2}}}
	committed := map[string]map[string]map[string]int64{"g": {"h1": {ResourceMemory: 6 * GiB, ResourceCores: 6}}}
	got := mergeOccupied(running, committed)
	if got["g"]["h1"][ResourceMemory] != 8*GiB || got["g"]["h1"][ResourceCores] != 8 {
		t.Errorf("merged = %v, want {mem:8Gi, cores:8}", got["g"]["h1"])
	}
}
