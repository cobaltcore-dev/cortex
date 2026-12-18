// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
)

const testHost = "host-1"
const testProject = "project-1"

func memMiB(mb uint64) resource.Quantity {
	return *resource.NewQuantity(int64(mb)*1024*1024, resource.BinarySI) //nolint:gosec
}

// crHostSlot builds a CR reservation slot placed on testHost for testProject. allocVM/allocMB set
// an existing confirmed allocation (partial slot); pass allocVM="" for an empty slot.
func crHostSlot(name string, specMB, allocMB uint64, allocVM string) *v1alpha1.Reservation {
	slot := &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.ReservationSpec{
			Type:       v1alpha1.ReservationTypeCommittedResource,
			TargetHost: testHost,
			Resources:  map[hv1.ResourceName]resource.Quantity{hv1.ResourceMemory: memMiB(specMB)},
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{
				ProjectID:       testProject,
				ResourceGroup:   "test-group",
				PrimaryResource: hv1.ResourceMemory,
			},
		},
		Status: v1alpha1.ReservationStatus{Host: testHost},
	}
	if allocVM != "" {
		slot.Status.CommittedResourceReservation = &v1alpha1.CommittedResourceReservationStatus{
			Allocation: map[string]v1alpha1.CommittedResourceAllocation{
				allocVM: {
					ObjectRef: corev1.ObjectReference{Name: allocVM},
					Resources: map[hv1.ResourceName]resource.Quantity{hv1.ResourceMemory: memMiB(allocMB)},
				},
			},
		}
	}
	return slot
}

// newHostPass constructs a hostAllocationPass with injected state, mirroring how
// slotImprovementPass tests bypass GetAllFlavorGroups/buildAllocatedResourcesMap. The slots are
// registered in the fake client so annotation patches can be read back.
func newHostPass(t *testing.T, hv *hv1.Hypervisor, vms []reservations.VM, slots ...*v1alpha1.Reservation) *hostAllocationPass {
	t.Helper()
	objs := make([]client.Object, len(slots))
	for i, s := range slots {
		objs[i] = s
	}
	k8sClient := buildPaygClient(t, objs...)
	return &hostAllocationPass{
		k8sClient:           k8sClient,
		vmSource:            &fakeVMSource{vms: vms},
		hvName:              hv.Name,
		hv:                  hv,
		az:                  hv.Labels["topology.kubernetes.io/zone"],
		logger:              logr.Discard(),
		flavorGroups:        map[string]compute.FlavorGroupFeature{"test-group": testFlavorGroup()},
		allocatedResources:  map[string]map[hv1.ResourceName]resource.Quantity{},
		vmsByProject:        make(map[string][]reservations.VM),
		candidatesByProject: make(map[string]map[string]PAYGCandidate),
		annotator:           slotAnnotator{k8sClient: k8sClient, logger: logr.Discard()},
	}
}

func slotValues(slots ...*v1alpha1.Reservation) []v1alpha1.Reservation {
	out := make([]v1alpha1.Reservation, len(slots))
	for i, s := range slots {
		out[i] = *s
	}
	return out
}

func withAnnotation(slot *v1alpha1.Reservation, vm string) *v1alpha1.Reservation {
	slot.Annotations = map[string]string{v1alpha1.AnnotationCandidateAllocation: vm}
	return slot
}

func annotationFromClient(t *testing.T, c client.Client, name string) string {
	t.Helper()
	var res v1alpha1.Reservation
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, &res); err != nil {
		t.Fatalf("get reservation %q: %v", name, err)
	}
	return res.Annotations[v1alpha1.AnnotationCandidateAllocation]
}

func TestHostAllocationPass_Run(t *testing.T) {
	// Single-slot cases: one host, its co-located VMs, one slot. Assert annotated count and annotation.
	tests := []struct {
		name           string
		hv             *hv1.Hypervisor
		vms            []reservations.VM
		slot           *v1alpha1.Reservation
		wantN          int
		wantAnnotation string
	}{
		{
			// Empty slot → phase 2 picks the largest candidate that fits.
			name: "empty slot annotated with largest-fit co-located PAYG VM",
			hv:   hvWithInstances(testHost, "az-1", activeInstance("vm-small"), activeInstance("vm-medium")),
			vms: []reservations.VM{
				vmOnHV("vm-small", testHost, "small", 8192),
				vmOnHV("vm-medium", testHost, "medium", 16384),
			},
			slot:           crHostSlot("empty", 16384, 0, ""),
			wantN:          1,
			wantAnnotation: "vm-medium",
		},
		{
			// Gap 8192 (24576 spec − 16384 used) → phase 1 picks smallest candidate covering it.
			name: "partial slot filled with smallest-fit candidate covering the gap",
			hv:   hvWithInstances(testHost, "az-1", activeInstance("vm-small"), activeInstance("vm-medium")),
			vms: []reservations.VM{
				vmOnHV("vm-small", testHost, "small", 8192),
				vmOnHV("vm-medium", testHost, "medium", 16384),
			},
			slot:           crHostSlot("partial", 24576, 16384, "vm-x"),
			wantN:          1,
			wantAnnotation: "vm-small",
		},
		{
			// VM on another host → not co-located, filtered out.
			name:           "no co-located candidate leaves slot unannotated",
			hv:             hvWithInstances(testHost, "az-1", activeInstance("vm-a")),
			vms:            []reservations.VM{vmOnHV("vm-a", "other-host", "small", 8192)},
			slot:           crHostSlot("empty", 8192, 0, ""),
			wantN:          0,
			wantAnnotation: "",
		},
		{
			// Annotation already correct → debit but no patch → counted.
			name:           "slot already holding the chosen candidate debits and is counted",
			hv:             hvWithInstances(testHost, "az-1", activeInstance("vm-a")),
			vms:            []reservations.VM{vmOnHV("vm-a", testHost, "small", 8192)},
			slot:           withAnnotation(crHostSlot("empty", 8192, 0, ""), "vm-a"),
			wantN:          1,
			wantAnnotation: "vm-a",
		},
		{
			// Stale annotation points at a departed VM → re-filled with the remaining co-located VM.
			name: "departed VM's slot re-filled with remaining co-located VM",
			hv:   hvWithInstances(testHost, "az-1", activeInstance("vm-stay")),
			vms: []reservations.VM{
				vmOnHV("vm-gone", "other-host", "medium", 16384),
				vmOnHV("vm-stay", testHost, "medium", 16384),
			},
			slot:           withAnnotation(crHostSlot("empty", 16384, 0, ""), "vm-gone"),
			wantN:          1,
			wantAnnotation: "vm-stay",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newHostPass(t, tt.hv, tt.vms, tt.slot)

			n, _, _, err := p.run(context.Background(), slotValues(tt.slot))
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if n != tt.wantN {
				t.Fatalf("annotated = %d, want %d", n, tt.wantN)
			}
			if got := annotationFromClient(t, p.k8sClient, tt.slot.Name); got != tt.wantAnnotation {
				t.Errorf("slot annotation = %q, want %q", got, tt.wantAnnotation)
			}
		})
	}

	// Distinct shape: two slots compete for one candidate, asserted across slots.
	t.Run("same VM not double-assigned across slots within one pass", func(t *testing.T) {
		hv := hvWithInstances(testHost, "az-1", activeInstance("vm-a"))
		vms := []reservations.VM{vmOnHV("vm-a", testHost, "small", 8192)}
		// Single candidate: first slot consumes vm-a's full remaining, second is left unannotated.
		s1 := crHostSlot("empty-1", 8192, 0, "")
		s2 := crHostSlot("empty-2", 8192, 0, "")
		p := newHostPass(t, hv, vms, s1, s2)

		n, _, _, err := p.run(context.Background(), slotValues(s1, s2))
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if n != 1 {
			t.Fatalf("annotated = %d, want 1", n)
		}
		annotatedCount := 0
		for _, name := range []string{"empty-1", "empty-2"} {
			if annotationFromClient(t, p.k8sClient, name) == "vm-a" {
				annotatedCount++
			}
		}
		if annotatedCount != 1 {
			t.Errorf("vm-a annotated on %d slots, want exactly 1", annotatedCount)
		}
	})
}

func TestRunHostLocalAnnotationPass_EarlyReturns(t *testing.T) {
	t.Run("hypervisor without AZ label returns 0", func(t *testing.T) {
		hv := hvWithInstances(testHost, "", activeInstance("vm-a"))
		k8sClient := buildPaygClient(t)
		n, _, _, _, err := runHostLocalAnnotationPass(context.Background(), k8sClient, &fakeVMSource{}, testHost, hv,
			[]v1alpha1.Reservation{*crHostSlot("empty", 8192, 0, "")}, logr.Discard())
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if n != 0 {
			t.Errorf("annotated = %d, want 0", n)
		}
	})

	t.Run("no CR slots on host returns 0", func(t *testing.T) {
		hv := hvWithInstances(testHost, "az-1", activeInstance("vm-a"))
		k8sClient := buildPaygClient(t)
		// Slot is on a different host → filtered out before any lookups.
		other := crHostSlot("elsewhere", 8192, 0, "")
		other.Status.Host = "other-host"
		n, _, _, _, err := runHostLocalAnnotationPass(context.Background(), k8sClient, &fakeVMSource{}, testHost, hv,
			[]v1alpha1.Reservation{*other}, logr.Discard())
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if n != 0 {
			t.Errorf("annotated = %d, want 0", n)
		}
	})
}
