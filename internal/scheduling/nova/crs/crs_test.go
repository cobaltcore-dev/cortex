// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package crs

import (
	"testing"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// makeSlot builds a Reservation slot for testing.
func makeSlot(projectID, flavorGroup string, totalMemMiB, allocatedMemMiB int64) v1alpha1.Reservation {
	res := v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{Name: "slot-" + flavorGroup},
		Spec: v1alpha1.ReservationSpec{
			Resources: map[hv1.ResourceName]resource.Quantity{
				hv1.ResourceMemory: *resource.NewQuantity(totalMemMiB*1024*1024, resource.BinarySI),
			},
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{
				ProjectID:     projectID,
				ResourceGroup: flavorGroup,
			},
		},
	}
	if allocatedMemMiB > 0 {
		res.Status.CommittedResourceReservation = &v1alpha1.CommittedResourceReservationStatus{
			Allocation: map[string]v1alpha1.CommittedResourceAllocation{
				"some-vm": {
					ObjectRef: corev1.ObjectReference{Name: "some-vm"},
					Resources: map[hv1.ResourceName]resource.Quantity{
						hv1.ResourceMemory: *resource.NewQuantity(allocatedMemMiB*1024*1024, resource.BinarySI),
					},
				},
			},
		}
	}
	return res
}

// makeCR builds a CommittedResource for testing.
func makeCR(state v1alpha1.CommitmentStatus, amountMiB, usedMiB int64) v1alpha1.CommittedResource {
	cr := v1alpha1.CommittedResource{
		Spec: v1alpha1.CommittedResourceSpec{
			State:  state,
			Amount: *resource.NewQuantity(amountMiB*1024*1024, resource.BinarySI),
		},
	}
	if usedMiB > 0 {
		cr.Status.Billing = &v1alpha1.BillingStatus{
			UsedResources: map[string]resource.Quantity{
				"memory": *resource.NewQuantity(usedMiB*1024*1024, resource.BinarySI),
			},
		}
	}
	return cr
}

func TestClassifyNoHostFound(t *testing.T) {
	const (
		proj  = "project-1"
		group = "kvm_v2_hana_s"
	)
	const MiB = int64(1024 * 1024)

	emptyEval := &SlotEvaluator{
		hvFreeMemory:       map[string]int64{},
		reservationsByHost: map[string][]v1alpha1.Reservation{},
	}

	evalWithSlot := func(totalMiB, allocMiB int64) *SlotEvaluator {
		slot := makeSlot(proj, group, totalMiB, allocMiB)
		return &SlotEvaluator{
			hvFreeMemory: map[string]int64{"host-1": 16384 * MiB},
			reservationsByHost: map[string][]v1alpha1.Reservation{
				"host-1": {slot},
			},
		}
	}

	tests := []struct {
		name         string
		activeCRs    []v1alpha1.CommittedResource
		eval         *SlotEvaluator
		inputHosts   []string
		vmMemBytes   int64
		expectedCase string
	}{
		{
			name:         "no_cr: no active CRs",
			activeCRs:    nil,
			eval:         emptyEval,
			inputHosts:   nil,
			vmMemBytes:   4096 * MiB,
			expectedCase: "no_cr",
		},
		{
			name: "cr_exhausted: CRs fully occupied (used == capacity)",
			activeCRs: []v1alpha1.CommittedResource{
				makeCR(v1alpha1.CommitmentStatusConfirmed, 8192, 8192),
			},
			eval:         emptyEval,
			inputHosts:   []string{"host-1"},
			vmMemBytes:   4096 * MiB,
			expectedCase: "cr_exhausted",
		},
		{
			name: "cr_exhausted: CRs fully occupied (used > capacity)",
			activeCRs: []v1alpha1.CommittedResource{
				makeCR(v1alpha1.CommitmentStatusConfirmed, 8192, 10000),
			},
			eval:         emptyEval,
			inputHosts:   []string{"host-1"},
			vmMemBytes:   4096 * MiB,
			expectedCase: "cr_exhausted",
		},
		{
			name: "cr_exhausted: multiple CRs, total used >= total capacity",
			activeCRs: []v1alpha1.CommittedResource{
				makeCR(v1alpha1.CommitmentStatusConfirmed, 4096, 4096),
				makeCR(v1alpha1.CommitmentStatusGuaranteed, 4096, 4096),
			},
			eval:         emptyEval,
			inputHosts:   []string{"host-1"},
			vmMemBytes:   4096 * MiB,
			expectedCase: "cr_exhausted",
		},
		{
			name: "slot_exhausted: CRs have capacity but slot fully allocated",
			activeCRs: []v1alpha1.CommittedResource{
				makeCR(v1alpha1.CommitmentStatusConfirmed, 8192, 4096),
			},
			eval:         evalWithSlot(8192, 8192), // slotRemaining=0 → skipped
			inputHosts:   []string{"host-1"},
			vmMemBytes:   4096 * MiB,
			expectedCase: "slot_exhausted",
		},
		{
			name: "slot_exhausted: CRs have capacity, no slots at all",
			activeCRs: []v1alpha1.CommittedResource{
				makeCR(v1alpha1.CommitmentStatusConfirmed, 8192, 0),
			},
			eval:         emptyEval,
			inputHosts:   []string{"host-1"},
			vmMemBytes:   4096 * MiB,
			expectedCase: "slot_exhausted",
		},
		{
			name: "slot_blocked: free slot exists on input host",
			activeCRs: []v1alpha1.CommittedResource{
				makeCR(v1alpha1.CommitmentStatusConfirmed, 8192, 4096),
			},
			eval:         evalWithSlot(8192, 0), // free slot; HV has 16384 MiB free → 8192 MiB available ≥ 4096
			inputHosts:   []string{"host-1"},
			vmMemBytes:   4096 * MiB,
			expectedCase: "slot_blocked",
		},
		{
			name: "slot_blocked: overfill — empty slot smaller than VM (remaining 2048 < vmMem 4096, but overfill formula passes)",
			activeCRs: []v1alpha1.CommittedResource{
				makeCR(v1alpha1.CommitmentStatusConfirmed, 8192, 4096),
			},
			eval:         evalWithSlot(2048, 0), // free 2048 MiB slot; 16384-2048+2048=16384 >= 4096
			inputHosts:   []string{"host-1"},
			vmMemBytes:   4096 * MiB,
			expectedCase: "slot_blocked",
		},
		{
			name: "slot_exhausted: slots for other project ignored",
			activeCRs: []v1alpha1.CommittedResource{
				makeCR(v1alpha1.CommitmentStatusConfirmed, 8192, 0),
			},
			eval: &SlotEvaluator{
				hvFreeMemory: map[string]int64{"host-1": 16384 * MiB},
				reservationsByHost: map[string][]v1alpha1.Reservation{
					"host-1": {makeSlot("other-project", group, 8192, 0)},
				},
			},
			inputHosts:   []string{"host-1"},
			vmMemBytes:   4096 * MiB,
			expectedCase: "slot_exhausted",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyNoHostFound(tt.activeCRs, tt.eval, tt.inputHosts, proj, group, tt.vmMemBytes)
			if got != tt.expectedCase {
				t.Errorf("ClassifyNoHostFound() = %q, want %q", got, tt.expectedCase)
			}
		})
	}
}

func TestReservationRemainingMemory(t *testing.T) {
	tests := []struct {
		name        string
		totalMemMiB int64
		usedMemMiB  int64
		wantBytes   int64
	}{
		{"empty slot", 8192, 0, 8192 * 1024 * 1024},
		{"partially used: slot=8192 vm=4096 → remaining=4096", 8192, 4096, 4096 * 1024 * 1024},
		{"fully used", 8192, 8192, 0},
		{"over-allocated (clamped to zero)", 4096, 8192, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := makeSlot("proj", "group", tt.totalMemMiB, tt.usedMemMiB)
			got := ReservationRemainingMemory(res)
			if got != tt.wantBytes {
				t.Errorf("ReservationRemainingMemory() = %d, want %d", got, tt.wantBytes)
			}
		})
	}
}
