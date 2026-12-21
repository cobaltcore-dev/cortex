// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package capacity

import (
	"context"
	"testing"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	compute "github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestReconcileAZ_WritesAttributed exercises the new model end-to-end: a running VM and an
// unused committed reservation are both pinned as occupied, and the contested free remainder is
// added on top, so Status.Attributed reflects occupied + contested and never dips below occupied.
func TestReconcileAZ_WritesAttributed(t *testing.T) {
	const (
		groupName = "g"
		az        = "qa-de-1a"
		memMB     = 4096 // smallest flavor = 4 GiB, 2 vCPU
	)

	scheme := newTestScheme(t)
	hv := newHypervisor("host-1", az, 16*GiB) // 16 GiB, 128 vCPU (memory binds)
	committed := &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{Name: "commit-1"},
		Spec: v1alpha1.ReservationSpec{
			Type:                         v1alpha1.ReservationTypeCommittedResource,
			AvailabilityZone:             az,
			TargetHost:                   "host-1",
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{ResourceGroup: groupName},
			Resources:                    map[hv1.ResourceName]resource.Quantity{hv1.ResourceMemory: mem("4Gi"), hv1.ResourceCPU: mem("2")},
		},
		// Unused (empty allocation) → full slot pinned as committed-unused.
		Status: v1alpha1.ReservationStatus{Host: "host-1", CommittedResourceReservation: &v1alpha1.CommittedResourceReservationStatus{}},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(hv, committed).
		WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}).
		Build()

	vmSource := &mockVMSource{vms: []reservations.VM{
		{FlavorName: groupName + "-small", CurrentHypervisor: "host-1", AvailabilityZone: az},
	}}
	scheduler := newMockSchedulerHosts([]string{"host-1"})
	ctrl := NewController(fakeClient, Config{TotalPipeline: "t", PlaceablePipeline: "p"}, vmSource, scheduler)

	small := compute.FlavorInGroup{Name: groupName + "-small", MemoryMB: memMB, VCPUs: 2}
	groupData := compute.FlavorGroupFeature{SmallestFlavor: small, Flavors: []compute.FlavorInGroup{small}}
	hvByName := map[string]hv1.Hypervisor{"host-1": *hv}
	groups := map[string]compute.FlavorGroupFeature{groupName: groupData}

	// available/occupied are built once by reconcileAll; construct them here from the fixtures.
	available := availableByHost(hvByName, []v1alpha1.Reservation{*committed})
	occupied := mergeOccupied(
		runningByGroupHost(vmSource.vms, groups),
		committedUnusedByGroupHost([]v1alpha1.Reservation{*committed}, groups),
	)

	ctrl.reconcileAZ(context.Background(), az, groups,
		hvByName, map[string]map[string]int64{}, nil, nil, map[vmUsageKey]vmUsage{}, available, occupied)

	var crd v1alpha1.FlavorGroupCapacity
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: crdNameFor(groupName, az)}, &crd); err != nil {
		t.Fatalf("get CRD: %v", err)
	}
	if crd.Status.Attributed == nil {
		t.Fatal("Status.Attributed is nil")
	}
	// occupied = running 4Gi/2 + committed-unused 4Gi/2 = 8Gi/4; available 16Gi → free 8Gi = 2
	// contested slots; attributed = 16Gi/8 → 4 smallest-flavor slots.
	if got := crd.Status.Attributed.Slots; got != 4 {
		t.Errorf("Attributed.Slots = %d, want 4", got)
	}
	gotMem := crd.Status.Attributed.Resources[ResourceMemory]
	if gotMem.Value() != 16*GiB {
		t.Errorf("Attributed memory = %d, want %d", gotMem.Value(), int64(16*GiB))
	}
	// Invariant: never below the 8Gi occupied floor (running + committed).
	if gotMem.Value() < 8*GiB {
		t.Errorf("Attributed memory %d below occupied floor %d", gotMem.Value(), int64(8*GiB))
	}
}
