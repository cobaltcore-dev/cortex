// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// newTestCRSlot creates a Reservation slot for commitment "abc123" / project "project-1".
// Pass nil statusAllocs for a slot with no confirmed VMs.
func newTestCRSlot(name string, memGiB int64, targetHost, resourceGroup string, statusAllocs map[string]v1alpha1.CommittedResourceAllocation) v1alpha1.Reservation {
	res := v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				v1alpha1.LabelReservationType: v1alpha1.ReservationTypeLabelCommittedResource,
			},
		},
		Spec: v1alpha1.ReservationSpec{
			TargetHost: targetHost,
			Resources: map[hv1.ResourceName]resource.Quantity{
				hv1.ResourceMemory: *resource.NewQuantity(memGiB*1024*1024*1024, resource.BinarySI),
			},
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{
				CommitmentUUID: "abc123",
				ProjectID:      "project-1",
				ResourceGroup:  resourceGroup,
				Creator:        "syncer",
			},
		},
	}
	if len(statusAllocs) > 0 {
		res.Status.CommittedResourceReservation = &v1alpha1.CommittedResourceReservationStatus{
			Allocation: statusAllocs,
		}
	}
	return res
}

// withAZ returns a copy of the reservation with the given availability zone set.
func withAZ(res v1alpha1.Reservation, az string) v1alpha1.Reservation {
	res.Spec.AvailabilityZone = az
	return res
}

// withDomainID returns a copy of the reservation with the given domain ID set.
func withDomainID(res v1alpha1.Reservation, domainID string) v1alpha1.Reservation {
	spec := *res.Spec.CommittedResourceReservation
	spec.DomainID = domainID
	res.Spec.CommittedResourceReservation = &spec
	return res
}

// withNoHostsFoundCondition stamps a NoHostsFound Ready=False condition aged by the given duration.
func withNoHostsFoundCondition(res v1alpha1.Reservation, age time.Duration) v1alpha1.Reservation {
	meta.SetStatusCondition(&res.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.ReservationConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             "NoHostsFound",
		LastTransitionTime: metav1.NewTime(time.Now().Add(-age)),
	})
	return res
}

// testFlavorGroups returns the default flavor groups map used across tests.
func testFlavorGroups() map[string]compute.FlavorGroupFeature {
	return map[string]compute.FlavorGroupFeature{"test-group": testFlavorGroup()}
}

// ============================================================================
// Tests: ApplyCommitmentState
// ============================================================================

func TestApplyCommitmentState(t *testing.T) {
	tests := []struct {
		name                string
		existingSlots       []v1alpha1.Reservation
		desiredMemoryGiB    int64
		desiredAZ           string
		desiredDomainID     string
		flavorGroupOverride map[string]compute.FlavorGroupFeature // nil = testFlavorGroups()
		maxSlots            int                                   // 0 = no limit
		noHostsFoundTTL     time.Duration                         // 0 = disabled
		wantError           bool
		wantRemovedCount    int // exact count; -1 = at least one
		ownerObject         client.Object
		validateRemoved     func(t *testing.T, removed []v1alpha1.Reservation)
		validateTouched     func(t *testing.T, touched []v1alpha1.Reservation)
		validateRemaining   func(t *testing.T, remaining []v1alpha1.Reservation)
	}{
		{
			name:             "creates reservations to match desired memory",
			desiredMemoryGiB: 24, // 3 × 8 GiB slots
			ownerObject:      &v1alpha1.CommittedResource{ObjectMeta: metav1.ObjectMeta{Name: "test-cr", UID: "test-uid-1234"}},
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) == 0 {
					t.Fatal("expected at least one reservation created")
				}
				var total int64
				for _, r := range touched {
					q := r.Spec.Resources[hv1.ResourceMemory]
					total += q.Value()
				}
				if want := int64(24 * 1024 * 1024 * 1024); total != want {
					t.Errorf("expected total memory %d, got %d", want, total)
				}
			},
		},
		{
			// Algorithm removes both 16 GiB slots and creates a new 8 GiB one.
			name: "removes excess reservations, remaining memory matches desired",
			existingSlots: []v1alpha1.Reservation{
				newTestCRSlot("commitment-abc123-0", 16, "", "test-group", nil),
				newTestCRSlot("commitment-abc123-1", 16, "", "test-group", nil),
			},
			desiredMemoryGiB: 8,
			wantRemovedCount: -1,
			validateRemaining: func(t *testing.T, remaining []v1alpha1.Reservation) {
				var total int64
				for _, r := range remaining {
					q := r.Spec.Resources[hv1.ResourceMemory]
					total += q.Value()
				}
				if want := int64(8 * 1024 * 1024 * 1024); total != want {
					t.Errorf("expected remaining memory %d, got %d", want, total)
				}
			},
		},
		{
			name: "zero desired memory removes all reservations",
			existingSlots: []v1alpha1.Reservation{
				newTestCRSlot("commitment-abc123-0", 8, "", "test-group", nil),
			},
			desiredMemoryGiB: 0,
			wantRemovedCount: 1,
			validateRemaining: func(t *testing.T, remaining []v1alpha1.Reservation) {
				if len(remaining) != 0 {
					t.Errorf("expected 0 remaining, got %d", len(remaining))
				}
			},
		},
		{
			name: "replaces reservation with wrong flavor group",
			existingSlots: []v1alpha1.Reservation{
				newTestCRSlot("commitment-abc123-0", 8, "", "wrong-group", nil),
			},
			desiredMemoryGiB: 8,
			wantRemovedCount: 1,
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 1 {
					t.Fatalf("expected 1 new reservation, got %d", len(touched))
				}
				if got := touched[0].Spec.CommittedResourceReservation.ResourceGroup; got != "test-group" {
					t.Errorf("expected flavor group test-group, got %s", got)
				}
			},
		},
		{
			name:                "unknown flavor group returns error",
			desiredMemoryGiB:    8,
			flavorGroupOverride: map[string]compute.FlavorGroupFeature{},
			wantError:           true,
		},
		{
			name: "deletion priority: unscheduled (no TargetHost) deleted before scheduled",
			existingSlots: []v1alpha1.Reservation{
				newTestCRSlot("commitment-abc123-0", 8, "host-1", "test-group", map[string]v1alpha1.CommittedResourceAllocation{"vm-123": {ObjectRef: corev1.ObjectReference{Name: "vm-123"}}}),
				newTestCRSlot("commitment-abc123-1", 8, "", "test-group", nil),
			},
			desiredMemoryGiB: 8,
			wantRemovedCount: 1,
			validateRemoved: func(t *testing.T, removed []v1alpha1.Reservation) {
				if removed[0].Spec.TargetHost != "" {
					t.Errorf("expected unscheduled reservation removed, got TargetHost=%q", removed[0].Spec.TargetHost)
				}
			},
			validateRemaining: func(t *testing.T, remaining []v1alpha1.Reservation) {
				if len(remaining) != 1 {
					t.Fatalf("expected 1 remaining, got %d", len(remaining))
				}
				if remaining[0].Spec.TargetHost == "" ||
					remaining[0].Status.CommittedResourceReservation == nil ||
					len(remaining[0].Status.CommittedResourceReservation.Allocation) == 0 {
					t.Error("expected scheduled reservation with allocations to remain")
				}
			},
		},
		{
			name: "deletion priority: unused scheduled (no allocations) deleted before allocated",
			existingSlots: []v1alpha1.Reservation{
				newTestCRSlot("commitment-abc123-0", 8, "host-1", "test-group", map[string]v1alpha1.CommittedResourceAllocation{"vm-123": {ObjectRef: corev1.ObjectReference{Name: "vm-123"}}}),
				newTestCRSlot("commitment-abc123-1", 8, "host-2", "test-group", nil),
			},
			desiredMemoryGiB: 8,
			wantRemovedCount: 1,
			validateRemoved: func(t *testing.T, removed []v1alpha1.Reservation) {
				if removed[0].Status.CommittedResourceReservation != nil &&
					len(removed[0].Status.CommittedResourceReservation.Allocation) != 0 {
					t.Error("expected reservation without allocations to be removed")
				}
			},
			validateRemaining: func(t *testing.T, remaining []v1alpha1.Reservation) {
				if len(remaining) != 1 {
					t.Fatalf("expected 1 remaining, got %d", len(remaining))
				}
				if remaining[0].Status.CommittedResourceReservation == nil ||
					len(remaining[0].Status.CommittedResourceReservation.Allocation) == 0 {
					t.Error("expected reservation with allocations to remain")
				}
			},
		},
		{
			name: "deletion priority: unscheduled removed first across mixed set",
			existingSlots: []v1alpha1.Reservation{
				newTestCRSlot("commitment-abc123-0", 8, "host-1", "test-group", map[string]v1alpha1.CommittedResourceAllocation{"vm-allocated": {ObjectRef: corev1.ObjectReference{Name: "vm-allocated"}}}),
				newTestCRSlot("commitment-abc123-1", 8, "host-2", "test-group", nil),
				newTestCRSlot("commitment-abc123-2", 8, "", "test-group", nil),
				newTestCRSlot("commitment-abc123-3", 8, "", "test-group", nil),
			},
			desiredMemoryGiB: 16,
			wantRemovedCount: 2,
			validateRemoved: func(t *testing.T, removed []v1alpha1.Reservation) {
				for _, r := range removed {
					if r.Spec.TargetHost != "" {
						t.Errorf("expected unscheduled reservations removed first, got TargetHost=%q on %s", r.Spec.TargetHost, r.Name)
					}
				}
			},
			validateRemaining: func(t *testing.T, remaining []v1alpha1.Reservation) {
				if len(remaining) != 2 {
					t.Fatalf("expected 2 remaining, got %d", len(remaining))
				}
				for _, r := range remaining {
					if r.Spec.TargetHost == "" {
						t.Errorf("expected scheduled reservations to remain, got empty TargetHost on %s", r.Name)
					}
				}
			},
		},
		// ----------------------------------------------------------------
		// AZ change must delete+recreate (re-placement required)
		// ----------------------------------------------------------------
		{
			// Bug: before the fix, AZ change was handled by syncReservationMetadata which
			// patched the spec in place, leaving the reservation pinned to a host in the wrong AZ.
			name: "AZ change on placed reservation triggers delete and recreate",
			existingSlots: []v1alpha1.Reservation{
				withAZ(newTestCRSlot("commitment-abc123-0", 8, "host-1", "test-group", nil), "az-old"),
			},
			desiredMemoryGiB: 8,
			desiredAZ:        "az-new",
			wantRemovedCount: 1,
			validateRemoved: func(t *testing.T, removed []v1alpha1.Reservation) {
				if got := removed[0].Spec.AvailabilityZone; got != "az-old" {
					t.Errorf("expected removed slot to have AZ az-old, got %q", got)
				}
			},
			validateRemaining: func(t *testing.T, remaining []v1alpha1.Reservation) {
				if len(remaining) != 1 {
					t.Fatalf("expected 1 remaining slot, got %d", len(remaining))
				}
				r := remaining[0]
				if got := r.Spec.AvailabilityZone; got != "az-new" {
					t.Errorf("expected recreated slot to have AZ az-new, got %q", got)
				}
				if r.Spec.TargetHost != "" {
					t.Errorf("expected recreated slot to have no TargetHost (pending re-placement), got %q", r.Spec.TargetHost)
				}
			},
		},
		{
			name: "AZ change on unplaced reservation also triggers delete and recreate",
			existingSlots: []v1alpha1.Reservation{
				withAZ(newTestCRSlot("commitment-abc123-0", 8, "", "test-group", nil), "az-old"),
			},
			desiredMemoryGiB: 8,
			desiredAZ:        "az-new",
			wantRemovedCount: 1,
			validateRemaining: func(t *testing.T, remaining []v1alpha1.Reservation) {
				if len(remaining) != 1 {
					t.Fatalf("expected 1 remaining slot, got %d", len(remaining))
				}
				if got := remaining[0].Spec.AvailabilityZone; got != "az-new" {
					t.Errorf("expected recreated slot to have AZ az-new, got %q", got)
				}
			},
		},
		{
			name: "matching AZ does not trigger delete",
			existingSlots: []v1alpha1.Reservation{
				withAZ(newTestCRSlot("commitment-abc123-0", 8, "host-1", "test-group", nil), "az-1"),
			},
			desiredMemoryGiB: 8,
			desiredAZ:        "az-1",
			wantRemovedCount: 0,
			validateRemaining: func(t *testing.T, remaining []v1alpha1.Reservation) {
				if len(remaining) != 1 {
					t.Fatalf("expected 1 remaining, got %d", len(remaining))
				}
				if remaining[0].Spec.TargetHost != "host-1" {
					t.Errorf("expected host-1 to be preserved, got %q", remaining[0].Spec.TargetHost)
				}
			},
		},
		// ----------------------------------------------------------------
		// DomainID change must be synced in place (no re-placement)
		// ----------------------------------------------------------------
		{
			// Bug: before the fix, DomainID was never synced — existing reservations silently
			// kept stale domain metadata if Limes updated project information.
			name: "DomainID change is synced in place without re-placement",
			existingSlots: []v1alpha1.Reservation{
				withDomainID(newTestCRSlot("commitment-abc123-0", 8, "host-1", "test-group", nil), "domain-old"),
			},
			desiredMemoryGiB: 8,
			desiredDomainID:  "domain-new",
			wantRemovedCount: 0,
			validateRemaining: func(t *testing.T, remaining []v1alpha1.Reservation) {
				if len(remaining) != 1 {
					t.Fatalf("expected 1 remaining, got %d", len(remaining))
				}
				r := remaining[0]
				if got := r.Spec.CommittedResourceReservation.DomainID; got != "domain-new" {
					t.Errorf("expected DomainID domain-new, got %q", got)
				}
				if r.Spec.TargetHost != "host-1" {
					t.Errorf("expected host-1 to be preserved (no re-placement), got %q", r.Spec.TargetHost)
				}
			},
		},
		// ----------------------------------------------------------------
		// MaxSlots limit
		// ----------------------------------------------------------------
		{
			name:             "max slots: rejects when new slots exceed limit",
			desiredMemoryGiB: 56, // 32+16+8 = 3 slots with testFlavorGroup
			maxSlots:         2,
			wantError:        true,
		},
		{
			name:             "max slots: allows when new slots are within limit",
			desiredMemoryGiB: 56, // 32+16+8 = 3 slots
			maxSlots:         3,
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 3 {
					t.Errorf("expected 3 slots created, got %d", len(touched))
				}
			},
		},
		{
			name: "max slots: only new blind-scheduler slots counted, existing slots excluded",
			existingSlots: []v1alpha1.Reservation{
				newTestCRSlot("commitment-abc123-0", 8, "", "test-group", nil),
				newTestCRSlot("commitment-abc123-1", 8, "", "test-group", nil),
			},
			desiredMemoryGiB: 56, // existing=16GiB, delta=40GiB → 32+8 = 2 new slots; maxSlots=2 allows it
			maxSlots:         2,
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				created := 0
				for _, r := range touched {
					if r.GenerateName == "commitment-abc123-" {
						created++
					}
				}
				if created != 2 {
					t.Errorf("expected 2 new slots created, got %d touched: %v", created, touched)
				}
			},
		},
		{
			name: "TTL: slot stuck in NoHostsFound beyond TTL is deleted and replaced",
			existingSlots: []v1alpha1.Reservation{
				withNoHostsFoundCondition(newTestCRSlot("commitment-abc123-0", 8, "", "test-group", nil), time.Hour),
			},
			desiredMemoryGiB: 8,
			noHostsFoundTTL:  30 * time.Minute,
			wantRemovedCount: 1,
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 1 {
					t.Fatalf("expected 1 new slot created, got %d", len(touched))
				}
			},
		},
		{
			name: "TTL: slot stuck in NoHostsFound within TTL is kept",
			existingSlots: []v1alpha1.Reservation{
				withNoHostsFoundCondition(newTestCRSlot("commitment-abc123-0", 8, "", "test-group", nil), time.Minute),
			},
			desiredMemoryGiB: 8,
			noHostsFoundTTL:  30 * time.Minute,
			wantRemovedCount: 0,
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 0 {
					t.Errorf("expected no new slots, got %d", len(touched))
				}
			},
		},
		{
			name:             "vram: nominal delta creates exact slot count, no leftover slot",
			desiredMemoryGiB: 4, // 4096 MiB = 4080 usable + 16 VRAM; remainder must be dropped
			flavorGroupOverride: map[string]compute.FlavorGroupFeature{
				"test-group": {
					Name: "test-group",
					Flavors: []compute.FlavorInGroup{
						{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
					},
					SmallestFlavor: compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
					LargestFlavor:  compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
				},
			},
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 1 {
					t.Fatalf("expected exactly 1 slot, got %d (VRAM leftover must not create a second slot)", len(touched))
				}
				wantMem := int64(4080) * 1024 * 1024
				q := touched[0].Spec.Resources[hv1.ResourceMemory]
				if got := q.Value(); got != wantMem {
					t.Errorf("slot memory: want %d (4080 MiB), got %d", wantMem, got)
				}
			},
		},
		{
			name:             "vram: N nominal slots creates exactly N slots, no leftover",
			desiredMemoryGiB: 12, // 3 × (4080 usable + 16 VRAM)
			flavorGroupOverride: map[string]compute.FlavorGroupFeature{
				"test-group": {
					Name: "test-group",
					Flavors: []compute.FlavorInGroup{
						{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
					},
					SmallestFlavor: compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
					LargestFlavor:  compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
				},
			},
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 3 {
					t.Fatalf("expected exactly 3 slots, got %d", len(touched))
				}
				wantMem := int64(4080) * 1024 * 1024
				for i, r := range touched {
					q := r.Spec.Resources[hv1.ResourceMemory]
					if got := q.Value(); got != wantMem {
						t.Errorf("slot %d memory: want %d (4080 MiB), got %d", i, wantMem, got)
					}
				}
			},
		},
	}

	scheme := newCRTestScheme(t)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := make([]client.Object, len(tt.existingSlots))
			for i := range tt.existingSlots {
				objects[i] = &tt.existingSlots[i]
			}
			k8sClient := newCRTestClient(scheme, objects...)
			manager := NewReservationManager(k8sClient, ReservationManagerConfig{MaxSlots: tt.maxSlots, NoHostsFoundTTL: tt.noHostsFoundTTL, OwnerObject: tt.ownerObject})

			flavorGroups := testFlavorGroups()
			if tt.flavorGroupOverride != nil {
				flavorGroups = tt.flavorGroupOverride
			}
			desiredState := &CommitmentState{
				CommitmentUUID:   "abc123",
				ProjectID:        "project-1",
				FlavorGroupName:  "test-group",
				TotalMemoryBytes: tt.desiredMemoryGiB * 1024 * 1024 * 1024,
				AvailabilityZone: tt.desiredAZ,
				DomainID:         tt.desiredDomainID,
			}

			applyResult, err := manager.ApplyCommitmentState(
				context.Background(), logr.Discard(), desiredState, flavorGroups, "syncer",
			)

			if tt.wantError {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			switch {
			case tt.wantRemovedCount > 0:
				if len(applyResult.RemovedReservations) != tt.wantRemovedCount {
					t.Fatalf("expected %d removed, got %d", tt.wantRemovedCount, len(applyResult.RemovedReservations))
				}
			case tt.wantRemovedCount == 0:
				if len(applyResult.RemovedReservations) != 0 {
					t.Errorf("expected 0 removed, got %d", len(applyResult.RemovedReservations))
				}
			case tt.wantRemovedCount == -1:
				if len(applyResult.RemovedReservations) == 0 {
					t.Fatal("expected at least one removed reservation")
				}
			}

			if tt.validateRemoved != nil {
				tt.validateRemoved(t, applyResult.RemovedReservations)
			}
			if tt.validateTouched != nil {
				tt.validateTouched(t, applyResult.TouchedReservations)
			}
			if tt.validateRemaining != nil {
				var remaining v1alpha1.ReservationList
				if err := k8sClient.List(context.Background(), &remaining); err != nil {
					t.Fatal(err)
				}
				tt.validateRemaining(t, remaining.Items)
			}
			for _, r := range applyResult.TouchedReservations {
				if tt.ownerObject != nil {
					if len(r.OwnerReferences) != 1 {
						t.Errorf("expected 1 owner reference, got %d", len(r.OwnerReferences))
						continue
					}
					if r.OwnerReferences[0].Name != tt.ownerObject.GetName() {
						t.Errorf("owner reference name: want %q, got %q", tt.ownerObject.GetName(), r.OwnerReferences[0].Name)
					}
					if r.OwnerReferences[0].UID != tt.ownerObject.GetUID() {
						t.Errorf("owner reference UID: want %q, got %q", tt.ownerObject.GetUID(), r.OwnerReferences[0].UID)
					}
					if r.OwnerReferences[0].Controller == nil || !*r.OwnerReferences[0].Controller {
						t.Error("expected Controller=true on owner reference")
					}
				} else if len(r.OwnerReferences) != 0 {
					t.Errorf("expected 0 owner references, got %d", len(r.OwnerReferences))
				}
			}
		})
	}

	vramFG := compute.FlavorGroupFeature{
		Name: "vram-group",
		Flavors: []compute.FlavorInGroup{
			{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
		},
		SmallestFlavor: compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
		LargestFlavor:  compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
	}
	t.Run("vram: countNewSlots with nominal delta returns correct slot count", func(t *testing.T) {
		delta := int64(4096) * 1024 * 1024 // 4080 usable + 16 VRAM
		got := countNewSlots(delta, vramFG)
		if got != 1 {
			t.Errorf("countNewSlots: want 1, got %d (VRAM remainder must not produce a second slot)", got)
		}
	})
	t.Run("vram: countNewSlots with N nominal slots returns N", func(t *testing.T) {
		delta := int64(3*4096) * 1024 * 1024 // 3 × (4080 + 16) MiB
		got := countNewSlots(delta, vramFG)
		if got != 3 {
			t.Errorf("countNewSlots: want 3, got %d", got)
		}
	})
}

// ============================================================================
// Tests: ApplyCommitmentState — PAYG pre-allocation (Phase 4.5)
// ============================================================================

func TestApplyCommitmentState_PAYG(t *testing.T) {
	const (
		az        = "test-az"
		projectID = "project-1"
		hvName    = "host-1"
		vmUUID    = "vm-payg-1"
	)
	fg := testFlavorGroup() // small=8GiB, medium=16GiB, large=32GiB

	// hvWithAZ returns an HV in az with one active instance.
	hvWithAZ := func(name string, instanceIDs ...string) *hv1.Hypervisor {
		instances := make([]hv1.Instance, len(instanceIDs))
		for i, id := range instanceIDs {
			instances[i] = hv1.Instance{ID: id, Name: id, Active: true}
		}
		return &hv1.Hypervisor{
			ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: map[string]string{"topology.kubernetes.io/zone": az},
			},
			Status: hv1.HypervisorStatus{Instances: instances},
		}
	}

	// paygVM returns a VM matching the test flavor group on hvName.
	paygVM := func(uuid, flavorName string) reservations.VM {
		return reservations.VM{
			UUID:              uuid,
			FlavorName:        flavorName,
			CurrentHypervisor: hvName,
		}
	}

	tests := []struct {
		name             string
		hypervisors      []*hv1.Hypervisor
		paygVMs          []reservations.VM // returned by fake VMSource
		existingSlots    []v1alpha1.Reservation
		desiredMemoryGiB int64
		enablePayg       bool // must be set true to activate PAYG; false = flag disabled (Phase 5 only)
		ownerObject      client.Object
		validateTouched  func(t *testing.T, touched []v1alpha1.Reservation)
	}{
		{
			name:             "PAYG VM found — slot created pre-allocated with TargetHost and Allocations",
			hypervisors:      []*hv1.Hypervisor{hvWithAZ(hvName, vmUUID)},
			paygVMs:          []reservations.VM{paygVM(vmUUID, "small")},
			enablePayg:       true,
			desiredMemoryGiB: 8,
			ownerObject:      &v1alpha1.CommittedResource{ObjectMeta: metav1.ObjectMeta{Name: "test-cr", UID: "test-uid-1234"}},
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 1 {
					t.Fatalf("want 1 slot, got %d", len(touched))
				}
				res := touched[0]
				if res.Spec.TargetHost != hvName {
					t.Errorf("TargetHost: want %q, got %q", hvName, res.Spec.TargetHost)
				}
				if res.Spec.CommittedResourceReservation == nil {
					t.Fatal("CommittedResourceReservation is nil")
				}
				if res.Annotations[v1alpha1.AnnotationCandidateAllocation] != "" {
					t.Errorf("expected no candidate annotation at creation, got %q", res.Annotations[v1alpha1.AnnotationCandidateAllocation])
				}
				if res.Spec.CommittedResourceReservation.ResourceName != "small" {
					t.Errorf("ResourceName: want %q, got %q", "small", res.Spec.CommittedResourceReservation.ResourceName)
				}
			},
		},
		{
			name:             "no PAYG VMs — falls through to Phase 5 (no TargetHost set)",
			hypervisors:      []*hv1.Hypervisor{hvWithAZ(hvName)}, // HV has no instances
			paygVMs:          nil,
			enablePayg:       true,
			desiredMemoryGiB: 8,
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 1 {
					t.Fatalf("want 1 slot from Phase 5, got %d", len(touched))
				}
				if touched[0].Spec.TargetHost != "" {
					t.Errorf("expected no TargetHost for blind slot, got %q", touched[0].Spec.TargetHost)
				}
				if touched[0].Annotations[v1alpha1.AnnotationCandidateAllocation] != "" {
					t.Error("expected no candidate VM annotation for blind slot")
				}
			},
		},
		{
			name:        "PAYG VM already allocated — excluded, slot goes to Phase 5",
			hypervisors: []*hv1.Hypervisor{hvWithAZ(hvName, vmUUID)},
			paygVMs:     []reservations.VM{paygVM(vmUUID, "small")},
			enablePayg:  true,
			existingSlots: []v1alpha1.Reservation{
				// Different commitment UUID so Phase 1 doesn't count it against our delta.
				func() v1alpha1.Reservation {
					s := withAZ(newTestCRSlot("other-cr-0", 8, hvName, "test-group",
						map[string]v1alpha1.CommittedResourceAllocation{vmUUID: {
							ObjectRef: corev1.ObjectReference{Name: vmUUID},
							Resources: map[hv1.ResourceName]resource.Quantity{
								hv1.ResourceMemory: *resource.NewQuantity(8*1024*1024*1024, resource.BinarySI),
							},
						}}), az)
					s.Spec.CommittedResourceReservation.CommitmentUUID = "other-uuid"
					return s
				}(),
			},
			desiredMemoryGiB: 8,
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 1 {
					t.Fatalf("want 1 slot, got %d", len(touched))
				}
				if touched[0].Spec.TargetHost != "" {
					t.Errorf("expected Phase 5 blind slot (no TargetHost), got %q", touched[0].Spec.TargetHost)
				}
			},
		},
		{
			name:        "PAYG VM larger than remaining delta — slot undersized, VM pre-allocated",
			hypervisors: []*hv1.Hypervisor{hvWithAZ(hvName, vmUUID)},
			paygVMs:     []reservations.VM{paygVM(vmUUID, "small")},
			enablePayg:  true,
			// delta = 4 GiB < VM 8 GiB — undersize path
			desiredMemoryGiB: 4,
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 1 {
					t.Fatalf("want 1 slot, got %d", len(touched))
				}
				res := touched[0]
				if res.Spec.TargetHost != hvName {
					t.Errorf("TargetHost: want %q, got %q", hvName, res.Spec.TargetHost)
				}
				if res.Annotations[v1alpha1.AnnotationCandidateAllocation] != "" {
					t.Errorf("expected no candidate annotation at creation, got %q", res.Annotations[v1alpha1.AnnotationCandidateAllocation])
				}
				wantMem := int64(4) * 1024 * 1024 * 1024
				memQty := res.Spec.Resources[hv1.ResourceMemory]
				gotMem := memQty.Value()
				if gotMem != wantMem {
					t.Errorf("slot memory: want %d, got %d", wantMem, gotMem)
				}
			},
		},
		{
			name:        "PAYG covers part of delta — remaining goes to Phase 5",
			hypervisors: []*hv1.Hypervisor{hvWithAZ(hvName, vmUUID)},
			paygVMs:     []reservations.VM{paygVM(vmUUID, "small")},
			enablePayg:  true,
			// delta = 16 GiB; PAYG covers 8, remaining 8 → Phase 5
			desiredMemoryGiB: 16,
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 2 {
					t.Fatalf("want 2 slots, got %d", len(touched))
				}
				var preAllocated, blind int
				for _, res := range touched {
					if res.Spec.TargetHost != "" {
						preAllocated++
					} else {
						blind++
					}
				}
				if preAllocated != 1 {
					t.Errorf("want 1 pre-allocated slot, got %d", preAllocated)
				}
				if blind != 1 {
					t.Errorf("want 1 blind slot, got %d", blind)
				}
			},
		},
		{
			name:             "EnablePaygPreAllocation=false — PAYG VM ignored, slot goes to Phase 5",
			hypervisors:      []*hv1.Hypervisor{hvWithAZ(hvName, vmUUID)},
			paygVMs:          []reservations.VM{paygVM(vmUUID, "small")},
			enablePayg:       false,
			desiredMemoryGiB: 8,
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 1 {
					t.Fatalf("want 1 slot, got %d", len(touched))
				}
				if touched[0].Spec.TargetHost != "" {
					t.Errorf("expected Phase 5 blind slot (no TargetHost), got %q", touched[0].Spec.TargetHost)
				}
				if touched[0].Annotations[v1alpha1.AnnotationCandidateAllocation] != "" {
					t.Error("expected no candidate VM annotation when flag is disabled")
				}
			},
		},
		{
			// delta=8GiB, candidates=[large=32GiB, small=8GiB]: best-fit picks small (exact fit),
			// not large (which would produce an undersized 8GiB slot on a 32GiB VM).
			name:             "best-fit: fitting candidate preferred over larger one",
			hypervisors:      []*hv1.Hypervisor{hvWithAZ(hvName, "vm-large", "vm-small")},
			paygVMs:          []reservations.VM{paygVM("vm-large", "large"), paygVM("vm-small", "small")},
			enablePayg:       true,
			desiredMemoryGiB: 8,
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 1 {
					t.Fatalf("want 1 slot, got %d", len(touched))
				}
				if touched[0].Spec.TargetHost != hvName {
					t.Errorf("TargetHost: want %q, got %q", hvName, touched[0].Spec.TargetHost)
				}
				if touched[0].Annotations[v1alpha1.AnnotationCandidateAllocation] != "" {
					t.Errorf("expected no candidate annotation at creation, got %q", touched[0].Annotations[v1alpha1.AnnotationCandidateAllocation])
				}
				// best-fit picks vm-small (8GiB exact fit); slot should be sized to delta = 8GiB
				wantMem := int64(8) * 1024 * 1024 * 1024
				memQty := touched[0].Spec.Resources[hv1.ResourceMemory]
				if got := memQty.Value(); got != wantMem {
					t.Errorf("slot memory: want %d (8GiB), got %d", wantMem, got)
				}
			},
		},
		{
			// delta=4GiB, candidates=[large=32GiB, small=8GiB]: no exact fit — picks smallest
			// oversized (small=8GiB) to minimise waste on the undersized slot.
			name:             "undersize fallback: smallest oversized candidate chosen",
			hypervisors:      []*hv1.Hypervisor{hvWithAZ(hvName, "vm-large", "vm-small")},
			paygVMs:          []reservations.VM{paygVM("vm-large", "large"), paygVM("vm-small", "small")},
			enablePayg:       true,
			desiredMemoryGiB: 4,
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				if len(touched) != 1 {
					t.Fatalf("want 1 slot, got %d", len(touched))
				}
				if touched[0].Spec.TargetHost != hvName {
					t.Errorf("TargetHost: want %q, got %q", hvName, touched[0].Spec.TargetHost)
				}
				if touched[0].Annotations[v1alpha1.AnnotationCandidateAllocation] != "" {
					t.Errorf("expected no candidate annotation at creation, got %q", touched[0].Annotations[v1alpha1.AnnotationCandidateAllocation])
				}
				// undersize: slot capped to delta (4GiB), not to VM size
				wantMem := int64(4) * 1024 * 1024 * 1024
				memQty := touched[0].Spec.Resources[hv1.ResourceMemory]
				if got := memQty.Value(); got != wantMem {
					t.Errorf("slot memory: want %d (delta), got %d", wantMem, got)
				}
			},
		},
		{
			// delta=40GiB, candidates=[large=32GiB, medium=16GiB, small=8GiB]:
			// round 1: largest fit = large (32GiB), delta remaining = 8GiB
			// round 2: largest fit = small (8GiB), delta remaining = 0
			// → 2 pre-allocated slots, large and small used; medium untouched.
			name: "multi-round: best-fit applied each round from remaining candidates",
			hypervisors: []*hv1.Hypervisor{
				hvWithAZ(hvName, "vm-large", "vm-medium", "vm-small"),
			},
			paygVMs: []reservations.VM{
				paygVM("vm-large", "large"),
				paygVM("vm-medium", "medium"),
				paygVM("vm-small", "small"),
			},
			enablePayg:       true,
			desiredMemoryGiB: 40,
			validateTouched: func(t *testing.T, touched []v1alpha1.Reservation) {
				// 2 PAYG slots (large=32GiB + small=8GiB = 40GiB exact); no blind slot needed.
				var preAllocated int
				slotSizes := make(map[int64]bool)
				for _, res := range touched {
					if res.Spec.TargetHost != "" {
						preAllocated++
						q := res.Spec.Resources[hv1.ResourceMemory]
						slotSizes[q.Value()] = true
					}
				}
				if preAllocated != 2 {
					t.Errorf("want 2 pre-allocated slots, got %d", preAllocated)
				}
				large := int64(32) * 1024 * 1024 * 1024
				small := int64(8) * 1024 * 1024 * 1024
				medium := int64(16) * 1024 * 1024 * 1024
				if !slotSizes[large] {
					t.Error("expected 32GiB slot (vm-large, round 1)")
				}
				if !slotSizes[small] {
					t.Error("expected 8GiB slot (vm-small, round 2)")
				}
				if slotSizes[medium] {
					t.Error("expected no 16GiB slot (vm-medium skipped, large+small = exact fit)")
				}
			},
		},
	}

	scheme := newCRTestScheme(t)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := make([]client.Object, 0, len(tt.hypervisors)+len(tt.existingSlots))
			for _, hv := range tt.hypervisors {
				objects = append(objects, hv)
			}
			for i := range tt.existingSlots {
				objects = append(objects, &tt.existingSlots[i])
			}
			k8sClient := newCRTestClient(scheme, objects...)

			mgr := NewReservationManager(k8sClient, ReservationManagerConfig{
				EnablePaygPreAllocation: tt.enablePayg,
				VMSource:                &fakeVMSource{vms: tt.paygVMs},
				OwnerObject:             tt.ownerObject,
			})

			desiredState := &CommitmentState{
				CommitmentUUID:   "abc123",
				ProjectID:        projectID,
				FlavorGroupName:  "test-group",
				TotalMemoryBytes: tt.desiredMemoryGiB * 1024 * 1024 * 1024,
				AvailabilityZone: az,
			}

			result, err := mgr.ApplyCommitmentState(
				context.Background(), logr.Discard(), desiredState, map[string]compute.FlavorGroupFeature{"test-group": fg}, "test",
			)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.validateTouched != nil {
				tt.validateTouched(t, result.TouchedReservations)
			}
			for _, r := range result.TouchedReservations {
				if tt.ownerObject != nil {
					if len(r.OwnerReferences) != 1 {
						t.Errorf("expected 1 owner reference, got %d", len(r.OwnerReferences))
						continue
					}
					if r.OwnerReferences[0].Name != tt.ownerObject.GetName() {
						t.Errorf("owner reference name: want %q, got %q", tt.ownerObject.GetName(), r.OwnerReferences[0].Name)
					}
					if r.OwnerReferences[0].UID != tt.ownerObject.GetUID() {
						t.Errorf("owner reference UID: want %q, got %q", tt.ownerObject.GetUID(), r.OwnerReferences[0].UID)
					}
					if r.OwnerReferences[0].Controller == nil || !*r.OwnerReferences[0].Controller {
						t.Error("expected Controller=true on owner reference")
					}
				} else if len(r.OwnerReferences) != 0 {
					t.Errorf("expected 0 owner references, got %d", len(r.OwnerReferences))
				}
			}
		})
	}

	// PAYG + VRAM: 4080 MiB PAYG VM absorbed, 16 MiB remainder must not create a blind-scheduler slot.
	t.Run("vram: PAYG candidate absorbed, 16 MiB remainder dropped in Phase 5", func(t *testing.T) {
		const vmID = "vm-vram-payg-1"
		vramGroup := compute.FlavorGroupFeature{
			Name: "test-group",
			Flavors: []compute.FlavorInGroup{
				{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
			},
			SmallestFlavor: compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
			LargestFlavor:  compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
		}
		k8sClient := newCRTestClient(scheme, hvWithAZ(hvName, vmID))
		mgr := NewReservationManager(k8sClient, ReservationManagerConfig{
			EnablePaygPreAllocation: true,
			VMSource:                &fakeVMSource{vms: []reservations.VM{paygVM(vmID, "vram-flavor")}},
		})
		desiredState := &CommitmentState{
			CommitmentUUID:   "abc123",
			ProjectID:        projectID,
			FlavorGroupName:  "test-group",
			TotalMemoryBytes: 4096 * 1024 * 1024, // 4096 MiB = 4080 usable + 16 VRAM
			AvailabilityZone: az,
		}
		result, err := mgr.ApplyCommitmentState(
			context.Background(), logr.Discard(), desiredState, map[string]compute.FlavorGroupFeature{"test-group": vramGroup}, "test",
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(result.TouchedReservations) != 1 {
			t.Fatalf("want 1 slot (PAYG only), got %d", len(result.TouchedReservations))
		}
		res := result.TouchedReservations[0]
		if res.Spec.TargetHost != hvName {
			t.Errorf("TargetHost: want %q, got %q", hvName, res.Spec.TargetHost)
		}
		if res.Annotations[v1alpha1.AnnotationCandidateAllocation] != "" {
			t.Errorf("expected no candidate annotation at creation, got %q", res.Annotations[v1alpha1.AnnotationCandidateAllocation])
		}
		wantMem := int64(4080) * 1024 * 1024
		memQty := res.Spec.Resources[hv1.ResourceMemory]
		if got := memQty.Value(); got != wantMem {
			t.Errorf("slot memory: want %d (4080 MiB), got %d", wantMem, got)
		}
	})
}

// ============================================================================
// Tests: MaxSlots only limits blind-scheduler slots (PAYG remapping excluded)
// ============================================================================

func TestApplyCommitmentState_MaxSlotsExcludesPAYG(t *testing.T) {
	const (
		az        = "test-az"
		projectID = "project-1"
		hvName    = "host-1"
	)
	fg := testFlavorGroup() // small=8GiB, medium=16GiB, large=32GiB

	hvWithAZ := func(name string, instanceIDs ...string) *hv1.Hypervisor {
		instances := make([]hv1.Instance, len(instanceIDs))
		for i, id := range instanceIDs {
			instances[i] = hv1.Instance{ID: id, Name: id, Active: true}
		}
		return &hv1.Hypervisor{
			ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: map[string]string{"topology.kubernetes.io/zone": az},
			},
			Status: hv1.HypervisorStatus{Instances: instances},
		}
	}

	paygVM := func(uuid, flavorName string) reservations.VM {
		return reservations.VM{
			UUID:              uuid,
			FlavorName:        flavorName,
			CurrentHypervisor: hvName,
		}
	}

	tests := []struct {
		name             string
		hypervisors      []*hv1.Hypervisor
		paygVMs          []reservations.VM
		existingSlots    []v1alpha1.Reservation
		desiredMemoryGiB int64
		maxSlots         int
		wantError        bool
	}{
		{
			// PAYG creates 4 slots, remaining delta needs 3 blind-scheduler slots.
			// MaxSlots=3 allows it because only blind-scheduler slots (3) are counted.
			name: "PAYG slots excluded from MaxSlots — passes when blind slots within limit",
			hypervisors: []*hv1.Hypervisor{
				hvWithAZ(hvName, "vm-1", "vm-2", "vm-3", "vm-4"),
			},
			paygVMs: []reservations.VM{
				paygVM("vm-1", "small"), // 8 GiB
				paygVM("vm-2", "small"), // 8 GiB
				paygVM("vm-3", "small"), // 8 GiB
				paygVM("vm-4", "small"), // 8 GiB → PAYG consumes 32 GiB, creates 4 slots
			},
			desiredMemoryGiB: 56, // delta=56GiB; PAYG=32GiB → remaining=24GiB → 3 blind slots
			maxSlots:         3,
			wantError:        false,
		},
		{
			// PAYG creates 1 slot, remaining delta needs 2 blind-scheduler slots.
			// MaxSlots=1 rejects because blind-scheduler slots (2) > limit (1).
			name: "blind-scheduler slots exceed MaxSlots — rejects regardless of PAYG",
			hypervisors: []*hv1.Hypervisor{
				hvWithAZ(hvName, "vm-1"),
			},
			paygVMs: []reservations.VM{
				paygVM("vm-1", "small"), // 8 GiB → PAYG=8GiB, 1 slot
			},
			desiredMemoryGiB: 32, // delta=32GiB; PAYG=8GiB → remaining=24GiB → 16+8=2 blind slots
			maxSlots:         1,
			wantError:        true,
		},
		{
			// Existing slots + PAYG slots present, but MaxSlots only limits blind-scheduler slots.
			name: "existing + PAYG do not count — only blind slots checked against limit",
			hypervisors: []*hv1.Hypervisor{
				hvWithAZ(hvName, "vm-1", "vm-2"),
			},
			paygVMs: []reservations.VM{
				paygVM("vm-1", "small"), // 8 GiB
				paygVM("vm-2", "small"), // 8 GiB → PAYG=16GiB, 2 slots
			},
			existingSlots: []v1alpha1.Reservation{
				withAZ(newTestCRSlot("commitment-abc123-0", 8, hvName, "test-group", nil), az),
			},
			desiredMemoryGiB: 32, // existing=8GiB, delta=24GiB; PAYG=16GiB → remaining=8GiB → 1 blind slot
			maxSlots:         1,  // 1 blind slot ≤ 1: passes
			wantError:        false,
		},
	}

	scheme := newCRTestScheme(t)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := make([]client.Object, 0, len(tt.hypervisors)+len(tt.existingSlots))
			for _, hv := range tt.hypervisors {
				objects = append(objects, hv)
			}
			for i := range tt.existingSlots {
				objects = append(objects, &tt.existingSlots[i])
			}
			k8sClient := newCRTestClient(scheme, objects...)

			mgr := NewReservationManager(k8sClient, ReservationManagerConfig{
				EnablePaygPreAllocation: true,
				VMSource:                &fakeVMSource{vms: tt.paygVMs},
				MaxSlots:                tt.maxSlots,
			})

			desiredState := &CommitmentState{
				CommitmentUUID:   "abc123",
				ProjectID:        projectID,
				FlavorGroupName:  "test-group",
				TotalMemoryBytes: tt.desiredMemoryGiB * 1024 * 1024 * 1024,
				AvailabilityZone: az,
			}

			_, err := mgr.ApplyCommitmentState(
				context.Background(), logr.Discard(), desiredState, map[string]compute.FlavorGroupFeature{"test-group": fg}, "test",
			)

			if tt.wantError {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				var slotErr *SlotLimitExceededError
				if !errors.As(err, &slotErr) {
					t.Errorf("expected SlotLimitExceededError, got %T: %v", err, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// ============================================================================
// Tests: newReservation flavor selection
// ============================================================================

func TestNewReservation_SelectsAppropriateFlavor(t *testing.T) {
	manager := &ReservationManager{}
	flavorGroup := testFlavorGroup()

	tests := []struct {
		name          string
		deltaMemory   int64
		expectedName  string
		expectedCores int64
	}{
		{
			name:          "fits large flavor",
			deltaMemory:   32768 * 1024 * 1024, // 32 GiB
			expectedName:  "large",
			expectedCores: 16,
		},
		{
			name:          "fits medium flavor",
			deltaMemory:   16384 * 1024 * 1024, // 16 GiB
			expectedName:  "medium",
			expectedCores: 8,
		},
		{
			name:          "fits small flavor",
			deltaMemory:   8192 * 1024 * 1024, // 8 GiB
			expectedName:  "small",
			expectedCores: 4,
		},
		{
			name:          "oversized uses largest available flavor",
			deltaMemory:   100 * 1024 * 1024 * 1024, // 100 GiB
			expectedName:  "large",
			expectedCores: 16,
		},
		{
			// delta < smallest flavor memory → selectFlavor falls back to the smallest flavor
			// but sets memoryBytes = delta (not flavor size), triggering proportional CPU scaling.
			name:          "sub-flavor slot: delta smaller than smallest flavor — CPU scaled proportionally to memory fraction",
			deltaMemory:   4 * 1024 * 1024 * 1024, // 4 GiB < smallest (8 GiB)
			expectedName:  "small",
			expectedCores: 2, // 4 vCPUs × (4 GiB / 8 GiB) = 2
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &CommitmentState{
				CommitmentUUID:   "test-uuid",
				ProjectID:        "project-1",
				FlavorGroupName:  "test-group",
				TotalMemoryBytes: tt.deltaMemory,
			}

			flavorInGroup, memoryBytes := selectFlavor(tt.deltaMemory, flavorGroup)
			reservation, err := manager.newReservation(state, flavorInGroup, memoryBytes, "syncer")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if reservation.Spec.CommittedResourceReservation.ResourceName != tt.expectedName {
				t.Errorf("expected flavor %s, got %s",
					tt.expectedName, reservation.Spec.CommittedResourceReservation.ResourceName)
			}
			cpuQuantity := reservation.Spec.Resources[hv1.ResourceCPU]
			if cpuQuantity.Value() != tt.expectedCores {
				t.Errorf("expected %d cores, got %d", tt.expectedCores, cpuQuantity.Value())
			}
		})
	}
}

// variableRatioFlavorGroup returns a flavor group with varying CPU:RAM ratios (GP-style).
// Flavors are sorted descending by memory then vCPUs, matching the knowledge extractor order.
func variableRatioFlavorGroup() compute.FlavorGroupFeature {
	minRatio := uint64(2048) // MiB/vCPU
	maxRatio := uint64(8192) // MiB/vCPU
	return compute.FlavorGroupFeature{
		Name: "gp-group",
		Flavors: []compute.FlavorInGroup{
			{Name: "c4_m32", VCPUs: 4, MemoryMB: 32768, DiskGB: 100}, // 8 GiB/vCPU
			{Name: "c8_m16", VCPUs: 8, MemoryMB: 16384, DiskGB: 50},  // 2 GiB/vCPU
			{Name: "c4_m8", VCPUs: 4, MemoryMB: 8192, DiskGB: 25},    // 2 GiB/vCPU
		},
		SmallestFlavor:  compute.FlavorInGroup{Name: "c4_m8", VCPUs: 4, MemoryMB: 8192, DiskGB: 25},
		LargestFlavor:   compute.FlavorInGroup{Name: "c4_m32", VCPUs: 4, MemoryMB: 32768, DiskGB: 100},
		RamCoreRatioMin: &minRatio,
		RamCoreRatioMax: &maxRatio,
	}
}

func TestNewReservation_VariableRatioGroup_SelectsLargestByMemoryFewestCPU(t *testing.T) {
	// For GP (variable CPU:RAM ratio) groups, flavor selection is driven by memory
	// descending. Among flavors at the same memory level, the one with fewest vCPUs
	// is preferred to minimize CPU blocking on the host.
	manager := &ReservationManager{}
	fg := variableRatioFlavorGroup()

	tests := []struct {
		name          string
		deltaMemoryMB int64
		wantFlavor    string
		wantCores     int64
	}{
		{
			name:          "delta fits c4_m32: picks largest by memory",
			deltaMemoryMB: 32768,
			wantFlavor:    "c4_m32",
			wantCores:     4,
		},
		{
			name:          "delta larger than all: picks largest (c4_m32)",
			deltaMemoryMB: 65536,
			wantFlavor:    "c4_m32",
			wantCores:     4,
		},
		{
			name:          "delta between c4_m32 and c8_m16: picks c8_m16",
			deltaMemoryMB: 24576, // 24 GiB — c8_m16 (16 GiB) fits, c4_m32 (32 GiB) doesn't
			wantFlavor:    "c8_m16",
			wantCores:     8,
		},
		{
			name:          "delta equals c8_m16: picks c8_m16 (only 16 GiB flavor)",
			deltaMemoryMB: 16384,
			wantFlavor:    "c8_m16",
			wantCores:     8,
		},
		{
			name:          "delta fits only c4_m8: picks smallest",
			deltaMemoryMB: 8192,
			wantFlavor:    "c4_m8",
			wantCores:     4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deltaBytes := tt.deltaMemoryMB * 1024 * 1024
			state := &CommitmentState{
				CommitmentUUID:  "test-uuid",
				ProjectID:       "project-1",
				FlavorGroupName: "gp-group",
			}
			flavorInGroup, memoryBytes := selectFlavor(deltaBytes, fg)
			res, err := manager.newReservation(state, flavorInGroup, memoryBytes, "test")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := res.Spec.CommittedResourceReservation.ResourceName; got != tt.wantFlavor {
				t.Errorf("flavor: want %s, got %s", tt.wantFlavor, got)
			}
			cpuQty := res.Spec.Resources[hv1.ResourceCPU]
			if got := cpuQty.Value(); got != tt.wantCores {
				t.Errorf("cores: want %d, got %d", tt.wantCores, got)
			}
		})
	}
}

// sameMemotyFlavorGroup returns a flavor group where two flavors share the same memory
// but differ in vCPU count, to exercise the fewest-vCPU tiebreak in selectFlavor.
func sameMemoryFlavorGroup() compute.FlavorGroupFeature {
	minRatio := uint64(2048) // MiB/vCPU
	maxRatio := uint64(4096) // MiB/vCPU
	return compute.FlavorGroupFeature{
		Name: "gp-same-mem",
		Flavors: []compute.FlavorInGroup{
			{Name: "c4_m16", VCPUs: 4, MemoryMB: 16384, DiskGB: 50}, // fewest vCPUs at 16 GiB
			{Name: "c8_m16", VCPUs: 8, MemoryMB: 16384, DiskGB: 50}, // more vCPUs at 16 GiB
			{Name: "c4_m8", VCPUs: 4, MemoryMB: 8192, DiskGB: 25},
		},
		SmallestFlavor:  compute.FlavorInGroup{Name: "c4_m8", VCPUs: 4, MemoryMB: 8192, DiskGB: 25},
		LargestFlavor:   compute.FlavorInGroup{Name: "c4_m16", VCPUs: 4, MemoryMB: 16384, DiskGB: 50},
		RamCoreRatioMin: &minRatio,
		RamCoreRatioMax: &maxRatio,
	}
}

func TestSelectFlavor_SameMemory_PrefersFewestCPU(t *testing.T) {
	// When two flavors share the same memory, selectFlavor must pick the one with
	// fewer vCPUs to avoid over-blocking CPU capacity on the host.
	fg := sameMemoryFlavorGroup()

	flavorInGroup, _ := selectFlavor(int64(16384)*1024*1024, fg)
	if got := flavorInGroup.Name; got != "c4_m16" {
		t.Errorf("want c4_m16 (fewest vCPUs at 16 GiB), got %s", got)
	}
	if got := flavorInGroup.VCPUs; got != 4 {
		t.Errorf("want 4 vCPUs, got %d", got)
	}
}

// ============================================================================
// Tests: selectFlavor
// ============================================================================

func TestSelectFlavor(t *testing.T) {
	defaultFG := testFlavorGroup() // small=8GiB/4c, medium=16GiB/8c, large=32GiB/16c

	tests := []struct {
		name          string
		deltaGiB      int64
		deltaMiB      int64 // used when deltaGiB==0
		flavorGroup   *compute.FlavorGroupFeature
		wantFlavor    string
		wantMemoryMiB int64
	}{
		{
			name:          "exact fit: picks that flavor",
			deltaGiB:      8,
			wantFlavor:    "small",
			wantMemoryMiB: 8 * 1024,
		},
		{
			name:          "delta between small and medium: picks small",
			deltaGiB:      12,
			wantFlavor:    "small",
			wantMemoryMiB: 8 * 1024,
		},
		{
			name:          "delta larger than all flavors: picks largest, memory = largest flavor size",
			deltaGiB:      100,
			wantFlavor:    "large",
			wantMemoryMiB: 32 * 1024,
		},
		{
			name:          "delta smaller than smallest flavor: falls back, memory = full delta",
			deltaGiB:      3,
			wantFlavor:    "small", // smallest flavor returned as fallback
			wantMemoryMiB: 3 * 1024,
		},
		{
			name:     "vram: usable delta fits flavor with VideoRAMMiB",
			deltaMiB: 4080, // usable bytes (TotalMemoryBytes = SmallestFlavor.MemoryMB × amount)
			flavorGroup: &compute.FlavorGroupFeature{
				Name: "vram-group",
				Flavors: []compute.FlavorInGroup{
					{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
				},
				SmallestFlavor: compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
				LargestFlavor:  compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
			},
			wantFlavor:    "vram-flavor",
			wantMemoryMiB: 4080,
		},
		{
			name:     "vram: nominal delta (usable + VRAM) picks flavor by usable size",
			deltaMiB: 4096, // 4080 usable + 16 VRAM
			flavorGroup: &compute.FlavorGroupFeature{
				Name: "vram-group",
				Flavors: []compute.FlavorInGroup{
					{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
				},
				SmallestFlavor: compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
				LargestFlavor:  compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
			},
			wantFlavor:    "vram-flavor",
			wantMemoryMiB: 4080,
		},
		{
			name:     "vram: nominal delta for 3 slots picks correct flavor",
			deltaMiB: 3 * 4096, // 3 × (4080 + 16) MiB
			flavorGroup: &compute.FlavorGroupFeature{
				Name: "vram-group",
				Flavors: []compute.FlavorInGroup{
					{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
				},
				SmallestFlavor: compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
				LargestFlavor:  compute.FlavorInGroup{Name: "vram-flavor", VCPUs: 2, MemoryMB: 4080, VideoRAMMiB: 16},
			},
			wantFlavor:    "vram-flavor",
			wantMemoryMiB: 4080,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fg := defaultFG
			if tt.flavorGroup != nil {
				fg = *tt.flavorGroup
			}
			deltaMiB := tt.deltaMiB
			if deltaMiB == 0 {
				deltaMiB = tt.deltaGiB * 1024
			}
			deltaBytes := deltaMiB * 1024 * 1024
			flavor, memoryBytes := selectFlavor(deltaBytes, fg)
			if flavor.Name != tt.wantFlavor {
				t.Errorf("flavor: want %s, got %s", tt.wantFlavor, flavor.Name)
			}
			wantBytes := tt.wantMemoryMiB * 1024 * 1024
			if memoryBytes != wantBytes {
				t.Errorf("memoryBytes: want %d, got %d", wantBytes, memoryBytes)
			}
		})
	}
}

// ============================================================================
// Tests: newPaygSizedReservation — proportional CPU slot sizing
// ============================================================================

func TestNewPaygSizedReservation_CPUScaling(t *testing.T) {
	state := &CommitmentState{
		CommitmentUUID:  "test-uuid",
		ProjectID:       "project-1",
		FlavorGroupName: "test-group",
		NamePrefix:      "test-slot-",
	}

	tests := []struct {
		name         string
		candidate    PAYGCandidate
		slotMemoryMB uint64
		flavorGroup  compute.FlavorGroupFeature
		wantCPU      int64
		wantMemoryMB int64
	}{
		{
			// Slot covers 100% of the VM memory: CPU = minCPUsForMemory (no scaling).
			name: "full-slot: slot = VM memory, CPU = full minCPUsForMemory",
			candidate: PAYGCandidate{
				VMID:       "vm-1",
				HVName:     "host-1",
				MemoryMB:   8192,
				CPUCores:   4,
				FlavorName: "small",
			},
			slotMemoryMB: 8192,
			flavorGroup: compute.FlavorGroupFeature{
				Name: "test-group",
				Flavors: []compute.FlavorInGroup{
					{Name: "small", VCPUs: 4, MemoryMB: 8192},
				},
			},
			wantCPU:      4, // 4 * 8192/8192 = 4
			wantMemoryMB: 8192,
		},
		{
			// Slot covers 50% of the VM memory: CPU = minCPUsForMemory / 2.
			name: "half-slot: slot = 50% VM memory, CPU halved",
			candidate: PAYGCandidate{
				VMID:       "vm-1",
				HVName:     "host-1",
				MemoryMB:   8192,
				CPUCores:   4,
				FlavorName: "small",
			},
			slotMemoryMB: 4096, // 50% of 8192 MiB
			flavorGroup: compute.FlavorGroupFeature{
				Name: "test-group",
				Flavors: []compute.FlavorInGroup{
					{Name: "small", VCPUs: 4, MemoryMB: 8192},
				},
			},
			wantCPU:      2, // 4 * 4096/8192 = 2
			wantMemoryMB: 4096,
		},
		{
			// Single flavor at this memory tier: minCPUsForMemory = candidate.CPUCores.
			// Scaling is purely proportional (minCPUs * slotMem / vmMem).
			name: "single-flavor group: minCPUsForMemory = candidate.CPUCores; scaling proportional",
			candidate: PAYGCandidate{
				VMID:       "vm-1",
				HVName:     "host-1",
				MemoryMB:   16384,
				CPUCores:   8,
				FlavorName: "medium",
			},
			slotMemoryMB: 8192, // 50% of 16384 MiB
			flavorGroup: compute.FlavorGroupFeature{
				Name: "test-group",
				Flavors: []compute.FlavorInGroup{
					{Name: "medium", VCPUs: 8, MemoryMB: 16384},
				},
			},
			wantCPU:      4, // 8 * 8192/16384 = 4
			wantMemoryMB: 8192,
		},
		{
			// Two flavors share the same memory tier but differ in CPU count.
			// minCPUsForMemory = the lower count (c60_m1920 = 60), not candidate's (c120_m1920 = 120).
			// 960 GiB slot on a 1920 GiB VM: 60 * 983040/1966080 = 30.
			name: "heterogeneous group: same memory, lower-CPU flavor drives minCPUsForMemory; 960 GiB slot → 30 CPUs",
			candidate: PAYGCandidate{
				VMID:       "vm-1",
				HVName:     "host-1",
				MemoryMB:   1966080, // 1920 GiB in MiB
				CPUCores:   120,
				FlavorName: "c120_m1920",
			},
			slotMemoryMB: 983040, // 960 GiB in MiB
			flavorGroup: compute.FlavorGroupFeature{
				Name: "test-group",
				Flavors: []compute.FlavorInGroup{
					{Name: "c120_m1920", VCPUs: 120, MemoryMB: 1966080},
					{Name: "c60_m1920", VCPUs: 60, MemoryMB: 1966080},
				},
			},
			wantCPU:      30, // min(120, 60)=60; 60 * 983040/1966080 = 30
			wantMemoryMB: 983040,
		},
		{
			// VM has 8 CPU total but 6 already allocated → RemainingCPUCores=2.
			// Proportional for a full slot would be 8; availableCPU cap wins: 2.
			name: "availableCPU cap: remaining CPU less than proportional → slot CPU capped at remaining",
			candidate: PAYGCandidate{
				VMID:       "vm-1",
				HVName:     "host-1",
				MemoryMB:   8192,
				CPUCores:   8,
				FlavorName: "small",
				AllocatedResources: map[hv1.ResourceName]resource.Quantity{
					hv1.ResourceCPU: *resource.NewQuantity(6, resource.DecimalSI),
				},
			},
			slotMemoryMB: 8192, // full slot → proportional would be 8
			flavorGroup: compute.FlavorGroupFeature{
				Name: "test-group",
				Flavors: []compute.FlavorInGroup{
					{Name: "small", VCPUs: 8, MemoryMB: 8192},
				},
			},
			wantCPU:      2, // RemainingCPUCores=2 < proportional=8 → capped at 2
			wantMemoryMB: 8192,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reservation, err := newPaygSizedReservation(state, tt.candidate, tt.slotMemoryMB, tt.candidate.RemainingCPUCores(), tt.flavorGroup, "test", nil, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			cpuQty := reservation.Spec.Resources[hv1.ResourceCPU]
			if got := cpuQty.Value(); got != tt.wantCPU {
				t.Errorf("CPU: want %d, got %d", tt.wantCPU, got)
			}

			wantMemBytes := tt.wantMemoryMB * 1024 * 1024
			memQty := reservation.Spec.Resources[hv1.ResourceMemory]
			if got := memQty.Value(); got != wantMemBytes {
				t.Errorf("memory: want %d (%d MiB), got %d", wantMemBytes, tt.wantMemoryMB, got)
			}
		})
	}
}

func TestPrimaryResourceForCommitment(t *testing.T) {
	tests := []struct {
		rt   v1alpha1.CommittedResourceType
		want hv1.ResourceName
	}{
		{v1alpha1.CommittedResourceTypeMemory, hv1.ResourceMemory},
		{"unknown", hv1.ResourceMemory},
		{"", hv1.ResourceMemory},
	}
	for _, tt := range tests {
		got := primaryResourceForCommitment(tt.rt)
		if got != tt.want {
			t.Errorf("primaryResourceForCommitment(%q) = %q, want %q", tt.rt, got, tt.want)
		}
	}
}
