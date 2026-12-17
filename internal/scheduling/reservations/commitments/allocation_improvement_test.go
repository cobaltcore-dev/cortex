// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"
	"testing"

	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	"github.com/go-logr/logr"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
)

// ============================================================================
// Helpers
// ============================================================================

func improvementScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add v1alpha1 scheme: %v", err)
	}
	return s
}

func buildImprovementClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(improvementScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource().
		Build()
}

// partialReservation creates a slot with some confirmed allocation and a known host.
// specMB is the total capacity; allocMB is already confirmed for vmUUID.
func partialReservation(name, host, vmUUID string, specMB, allocMB uint64) *v1alpha1.Reservation { //nolint:unparam
	res := &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.ReservationSpec{
			Type:                         v1alpha1.ReservationTypeCommittedResource,
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{CommitmentUUID: "cr-1"},
			Resources: map[hv1.ResourceName]resource.Quantity{
				hv1.ResourceMemory: *resource.NewQuantity(int64(specMB)*1024*1024, resource.BinarySI), //nolint:gosec
			},
		},
		Status: v1alpha1.ReservationStatus{
			Host: host,
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationStatus{
				Allocation: map[string]v1alpha1.CommittedResourceAllocation{
					vmUUID: {
						Resources: map[hv1.ResourceName]resource.Quantity{
							hv1.ResourceMemory: *resource.NewQuantity(int64(allocMB)*1024*1024, resource.BinarySI), //nolint:gosec
						},
					},
				},
			},
		},
	}
	return res
}

// emptyReservation creates an unallocated slot (no confirmed allocation).
func emptyReservation(name, host string, specMB uint64) *v1alpha1.Reservation {
	return &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.ReservationSpec{
			Type:                         v1alpha1.ReservationTypeCommittedResource,
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{CommitmentUUID: "cr-1"},
			Resources: map[hv1.ResourceName]resource.Quantity{
				hv1.ResourceMemory: *resource.NewQuantity(int64(specMB)*1024*1024, resource.BinarySI), //nolint:gosec
			},
		},
		Status: v1alpha1.ReservationStatus{Host: host},
	}
}

// paygCandidate builds a PAYGCandidate with optional pre-existing allocation.
func paygCandidate(vmID, hvName, flavorName string, totalMB, allocatedMB uint64) PAYGCandidate {
	c := PAYGCandidate{
		VMID:       vmID,
		HVName:     hvName,
		FlavorName: flavorName,
		MemoryMB:   totalMB,
	}
	if allocatedMB > 0 {
		c.AllocatedResources = map[hv1.ResourceName]resource.Quantity{
			hv1.ResourceMemory: *resource.NewQuantity(int64(allocatedMB)*1024*1024, resource.BinarySI), //nolint:gosec
		}
	}
	return c
}

// candidateIndex builds the HV→VMID→PAYGCandidate map expected by slotImprovementPass.
func candidateIndex(candidates ...PAYGCandidate) map[string]map[string]PAYGCandidate {
	idx := make(map[string]map[string]PAYGCandidate)
	for _, c := range candidates {
		if idx[c.HVName] == nil {
			idx[c.HVName] = make(map[string]PAYGCandidate)
		}
		idx[c.HVName][c.VMID] = c
	}
	return idx
}

// getAnnotation fetches the AnnotationCandidateAllocation from a reservation in the fake client.
func getAnnotation(t *testing.T, k8sClient client.Client, name string) string {
	t.Helper()
	var res v1alpha1.Reservation
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: name}, &res); err != nil {
		t.Fatalf("get reservation %q: %v", name, err)
	}
	return res.Annotations[v1alpha1.AnnotationCandidateAllocation]
}

// remainingMB reads the remaining memory in MB from a candidate in the index.
func remainingMB(idx map[string]map[string]PAYGCandidate, hvName, vmID string) uint64 {
	if byVM, ok := idx[hvName]; ok {
		if c, ok := byVM[vmID]; ok {
			return c.RemainingMemoryMB()
		}
	}
	return 0
}

// testCR returns a minimal CommittedResource valid for FromCommittedResource and newPaygSizedReservation.
func testCR() *v1alpha1.CommittedResource {
	return &v1alpha1.CommittedResource{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cr"},
		Spec: v1alpha1.CommittedResourceSpec{
			CommitmentUUID:   "test-commit-uuid",
			FlavorGroupName:  "test-group",
			ResourceType:     v1alpha1.CommittedResourceTypeMemory,
			AvailabilityZone: "az1",
			ProjectID:        "proj-1",
			DomainID:         "dom-1",
			Amount:           resource.MustParse("1024Gi"),
			State:            v1alpha1.CommitmentStatusConfirmed,
		},
	}
}

// ============================================================================
// Shared phase test runner
// ============================================================================

// phaseWant holds the per-test expected outcomes used by runSlotPhaseTest.
// Fields are nil/empty when not relevant to the phase under test.
type phaseWant struct {
	// Phases 1 & 2: slot name → expected AnnotationCandidateAllocation VMID ("" = no annotation).
	annotations map[string]string
	// All phases: "hvName/vmID" → expected remaining MB after the pass.
	remainingMB map[string]uint64
	// Phases 1 & 2: slot name → expected MB recorded in updatedSlotsAllocationResources.
	// A non-nil map (even if empty) also triggers an "unexpected entries" check.
	updatedSlots map[string]uint64
	// Phase 3: slot names that must be absent after the run.
	deletedSlots []string
	// Phase 3: slot names that must still exist after the run.
	survivingSlots []string
	// Phase 3: new slots expected to be created, keyed by TargetHost.
	// Value is the expected GenerateName prefix. Use newSlotsSizeMB to also check slot memory.
	newSlots map[string]string
	// Phase 3: TargetHost → expected slot memory in MB for new slots (optional, 0 = skip check).
	newSlotsSizeMB map[string]uint64
}

// runSlotPhaseTest is the shared runner for all three slot-improvement phase tests.
// It registers all slots in the fake client, constructs a slotImprovementPass, invokes
// runPhase, and then checks all assertions declared in want.
//
// partialSlots are used as p.partialSlots. emptySlots are used as p.emptySlots.
//
// updatedBefore pre-populates updatedSlotsAllocationResources before the phase runs,
// simulating slots already committed by an earlier phase.
func runSlotPhaseTest(
	t *testing.T,
	partialSlots []*v1alpha1.Reservation,
	emptySlots []*v1alpha1.Reservation,
	candidates []PAYGCandidate,
	updatedBefore map[string]resource.Quantity,
	runPhase func(context.Context, *slotImprovementPass) error,
	want phaseWant,
) {

	t.Helper()

	// Register all slot objects in the fake k8s client.
	var objs []client.Object
	for _, s := range partialSlots {
		objs = append(objs, s)
	}
	for _, s := range emptySlots {
		objs = append(objs, s)
	}
	k8sClient := buildImprovementClient(t, objs...)

	// Convert pointer slices to value slices for the pass struct.
	pSlots := make([]v1alpha1.Reservation, len(partialSlots))
	for i, s := range partialSlots {
		pSlots[i] = *s
	}
	eSlots := make([]v1alpha1.Reservation, len(emptySlots))
	for i, s := range emptySlots {
		eSlots[i] = *s
	}

	// Build candidate index (nil when candidates is nil — tests nil guard).
	var idx map[string]map[string]PAYGCandidate
	if candidates != nil {
		idx = candidateIndex(candidates...)
	}

	updated := updatedBefore
	if updated == nil {
		updated = make(map[string]resource.Quantity)
	}

	scheme := improvementScheme(t)
	p := &slotImprovementPass{
		cr:                              testCR(),
		k8sClient:                       k8sClient,
		scheme:                          scheme,
		flavorGroup:                     testFlavorGroup(),
		candidatesByHV:                  idx,
		partialSlots:                    pSlots,
		emptySlots:                      eSlots,
		updatedSlotsAllocationResources: updated,
		annotator:                       slotAnnotator{k8sClient: k8sClient, logger: logr.Discard()},
		logger:                          logr.Discard(),
	}

	if err := runPhase(context.Background(), p); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Check annotations on existing slots (phases 1 & 2).
	for slotName, wantVM := range want.annotations {
		got := getAnnotation(t, k8sClient, slotName)
		if got != wantVM {
			t.Errorf("slot %q: want annotation %q, got %q", slotName, wantVM, got)
		}
	}

	// Check remaining MB in candidatesByHV after the pass.
	for key, wantMB := range want.remainingMB {
		var hvName, vmID string
		for i, ch := range key {
			if ch == '/' {
				hvName = key[:i]
				vmID = key[i+1:]
				break
			}
		}
		gotMB := remainingMB(p.candidatesByHV, hvName, vmID)
		if gotMB != wantMB {
			t.Errorf("candidate %q: want remaining %d MB, got %d MB", key, wantMB, gotMB)
		}
	}

	// Check updatedSlotsAllocationResources entries (phases 1 & 2).
	for slotName, wantMB := range want.updatedSlots {
		qty, ok := p.updatedSlotsAllocationResources[slotName]
		if !ok {
			t.Errorf("slot %q: expected entry in updatedSlotsAllocationResources, not found", slotName)
			continue
		}
		gotMB := uint64(qty.Value()) / (1024 * 1024) //nolint:gosec
		if gotMB != wantMB {
			t.Errorf("slot %q: want updated MB %d, got %d", slotName, wantMB, gotMB)
		}
	}

	// No unexpected entries in updatedSlotsAllocationResources.
	// Only checked when want.updatedSlots is non-nil; a nil map means "don't enforce the
	// no-unexpected-entries invariant" (used by phase 3 and no-op cases).
	if want.updatedSlots != nil {
		for slotName := range p.updatedSlotsAllocationResources {
			if _, expected := want.updatedSlots[slotName]; !expected {
				// Also allow entries that were pre-populated via updatedBefore.
				if _, pre := updatedBefore[slotName]; !pre {
					t.Errorf("slot %q: unexpected entry in updatedSlotsAllocationResources", slotName)
				}
			}
		}
	}

	// Phase 3 slot existence checks.
	for _, name := range want.deletedSlots {
		var res v1alpha1.Reservation
		err := k8sClient.Get(context.Background(), client.ObjectKey{Name: name}, &res)
		if err == nil {
			t.Errorf("slot %q should have been deleted but still exists", name)
		} else if !k8serrors.IsNotFound(err) {
			t.Fatalf("unexpected error checking slot %q: %v", name, err)
		}
	}
	for _, name := range want.survivingSlots {
		var res v1alpha1.Reservation
		if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: name}, &res); err != nil {
			t.Errorf("slot %q should still exist but was not found: %v", name, err)
		}
	}

	// Phase 3 new-slot checks: list all reservations, find slots not in the pre-registered set,
	// verify each has the expected GenerateName prefix and annotation.
	if want.newSlots != nil {
		preExisting := make(map[string]bool)
		for _, s := range partialSlots {
			preExisting[s.Name] = true
		}
		for _, s := range emptySlots {
			preExisting[s.Name] = true
		}

		var allRes v1alpha1.ReservationList
		if err := k8sClient.List(context.Background(), &allRes); err != nil {
			t.Fatalf("list reservations for new-slot check: %v", err)
		}
		// Build map: TargetHost → GenerateName for new (non-pre-existing) slots.
		found := make(map[string]v1alpha1.Reservation)
		for _, res := range allRes.Items {
			if preExisting[res.Name] {
				continue
			}
			found[res.Spec.TargetHost] = res
		}
		for wantHost, wantGenName := range want.newSlots {
			gotRes, ok := found[wantHost]
			if !ok {
				t.Errorf("expected new slot on host %q was not created", wantHost)
				continue
			}
			if gotRes.GenerateName != wantGenName {
				t.Errorf("new slot for host %q: want GenerateName %q, got %q", wantHost, wantGenName, gotRes.GenerateName)
			}
			if wantMB, check := want.newSlotsSizeMB[wantHost]; check && wantMB != 0 {
				q := gotRes.Spec.Resources[hv1.ResourceMemory]
				gotMB := uint64(q.Value()) / (1024 * 1024) //nolint:gosec // memory values won't overflow
				if gotMB != wantMB {
					t.Errorf("new slot on host %q: want %d MiB, got %d MiB", wantHost, wantMB, gotMB)
				}
			}
		}
		if len(found) != len(want.newSlots) {
			t.Errorf("new slots: got %d, want %d", len(found), len(want.newSlots))
		}
	}
}

// ============================================================================
// Tests: runPhase1FillPartially
// ============================================================================

func TestRunPhase1FillPartially(t *testing.T) {
	tests := []struct {
		name string

		// partialSlots is the pre-filtered, pre-sorted input (mirrors what improveSlotAllocations
		// populates in slotImprovementPass.partialSlots). All objects are also registered in the
		// fake k8s client so annotation checks work.
		partialSlots []*v1alpha1.Reservation
		candidates   []PAYGCandidate

		want phaseWant
	}{
		{
			name: "nil candidatesByHV — no-op",
			partialSlots: []*v1alpha1.Reservation{
				partialReservation("slot-1", "host-1", "old-vm", 32768, 8192),
			},
			candidates: nil, // triggers nil guard at start of phase 1
			want: phaseWant{
				annotations: map[string]string{"slot-1": ""},
			},
		},
		{
			name: "no candidates on host — partial slot skipped",
			partialSlots: []*v1alpha1.Reservation{
				partialReservation("slot-1", "host-1", "old-vm", 32768, 8192),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-2", "large", 32768, 0), // different host
			},
			want: phaseWant{
				annotations: map[string]string{"slot-1": ""},
			},
		},
		{
			name: "exact fit candidate picked",
			// gap = 32768 - 8192 = 24576 MB; candidate has exactly 24576 MB remaining
			partialSlots: []*v1alpha1.Reservation{
				partialReservation("slot-1", "host-1", "old-vm", 32768, 8192),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-1", "medium", 24576, 0),
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-1": "vm-a"},
				remainingMB:  map[string]uint64{"host-1/vm-a": 0},
				updatedSlots: map[string]uint64{"slot-1": 24576},
			},
		},
		{
			name: "candidate larger than gap — only gap committed",
			// gap = 32768 - 16384 = 16384; candidate has 32768 MB
			partialSlots: []*v1alpha1.Reservation{
				partialReservation("slot-1", "host-1", "old-vm", 32768, 16384),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-1", "large", 32768, 0),
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-1": "vm-a"},
				remainingMB:  map[string]uint64{"host-1/vm-a": 32768 - 16384},
				updatedSlots: map[string]uint64{"slot-1": 16384},
			},
		},
		{
			name: "smallest candidate >= gap selected among multiple",
			// gap = 32768 - 8192 = 24576; candidates: 16384, 24576, 32768 — pick 24576
			partialSlots: []*v1alpha1.Reservation{
				partialReservation("slot-1", "host-1", "old-vm", 32768, 8192),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-small", "host-1", "small", 16384, 0),
				paygCandidate("vm-exact", "host-1", "medium", 24576, 0),
				paygCandidate("vm-large", "host-1", "large", 32768, 0),
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-1": "vm-exact"},
				remainingMB:  map[string]uint64{"host-1/vm-exact": 0, "host-1/vm-small": 16384, "host-1/vm-large": 32768},
				updatedSlots: map[string]uint64{"slot-1": 24576},
			},
		},
		{
			name: "all candidates smaller than gap — largest picked",
			// gap = 32768; candidates: 8192, 16384 — both smaller, pick 16384
			partialSlots: []*v1alpha1.Reservation{
				partialReservation("slot-1", "host-1", "old-vm", 32768+8192, 8192),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-small", "host-1", "small", 8192, 0),
				paygCandidate("vm-medium", "host-1", "medium", 16384, 0),
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-1": "vm-medium"},
				remainingMB:  map[string]uint64{"host-1/vm-medium": 0, "host-1/vm-small": 8192},
				updatedSlots: map[string]uint64{"slot-1": 16384},
			},
		},
		{
			name: "partially-allocated candidate — only remaining portion committed",
			// gap = 32768 - 8192 = 24576; vm-a has 32768 total but 16384 already allocated → 16384 remaining
			partialSlots: []*v1alpha1.Reservation{
				partialReservation("slot-1", "host-1", "old-vm", 32768, 8192),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-1", "large", 32768, 16384),
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-1": "vm-a"},
				remainingMB:  map[string]uint64{"host-1/vm-a": 0},
				updatedSlots: map[string]uint64{"slot-1": 16384},
			},
		},
		{
			name: "largest-gap slot processed first; shared candidate depleted",
			// partialSlots is pre-sorted (slot-big first); slot-big consumes vm-a; slot-small finds nothing
			partialSlots: []*v1alpha1.Reservation{
				partialReservation("slot-big", "host-1", "old-vm-b", 32768, 8192),   // gap 24576
				partialReservation("slot-small", "host-1", "old-vm-s", 16384, 8192), // gap 8192
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-1", "medium", 24576, 0),
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-big": "vm-a", "slot-small": ""},
				remainingMB:  map[string]uint64{"host-1/vm-a": 0},
				updatedSlots: map[string]uint64{"slot-big": 24576},
			},
		},
		{
			name:         "empty partialSlots — no-op",
			partialSlots: nil,
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-1", "large", 32768, 0),
			},
			want: phaseWant{
				updatedSlots: map[string]uint64{}, // non-nil: enforce no unexpected entries
			},
		},
		{
			name: "zero-remaining candidate skipped",
			// vm-zero is fully allocated (remaining = 0); selectLocalCandidate excludes it
			partialSlots: []*v1alpha1.Reservation{
				partialReservation("slot-1", "host-1", "old-vm", 32768, 8192),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-zero", "host-1", "large", 32768, 32768), // allocatedMB == totalMB
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-1": ""},
				updatedSlots: map[string]uint64{},
			},
		},
		{
			name: "annotation already holds candidate — debit applied, counted as progress",
			// slot-1 has the annotation already set to vm-a; selecting vm-a again must still
			// debit the candidate and count the slot as annotated (patched=true).
			partialSlots: []*v1alpha1.Reservation{
				func() *v1alpha1.Reservation {
					r := partialReservation("slot-1", "host-1", "old-vm", 32768, 8192)
					r.Annotations = map[string]string{v1alpha1.AnnotationCandidateAllocation: "vm-a"}
					return r
				}(),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-1", "large", 32768, 0),
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-1": "vm-a"},
				remainingMB:  map[string]uint64{"host-1/vm-a": 8192}, // 32768 - 24576 (gap)
				updatedSlots: map[string]uint64{"slot-1": 24576},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runSlotPhaseTest(t,
				tc.partialSlots,
				nil, // phase 1 does not use emptySlots
				tc.candidates,
				nil, // no pre-populated updatedSlotsAllocationResources
				func(ctx context.Context, p *slotImprovementPass) error {
					p.runPhase1FillPartially(ctx)
					return nil
				},
				tc.want,
			)
		})
	}
}

// ============================================================================
// Tests: runPhase2FillSameHost
// ============================================================================

func TestRunPhase2FillSameHost(t *testing.T) {
	tests := []struct {
		name string

		// emptySlots is the pre-filtered, pre-sorted input (mirrors slotImprovementPass.emptySlots).
		emptySlots    []*v1alpha1.Reservation
		candidates    []PAYGCandidate
		updatedBefore map[string]resource.Quantity // pre-populated updatedSlotsAllocationResources

		want phaseWant
	}{
		{
			name: "nil candidatesByHV — no-op",
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-1", "host-1", 32768),
			},
			candidates: nil,
			want: phaseWant{
				annotations: map[string]string{"slot-1": ""},
			},
		},
		{
			name: "no candidates on host — empty slot skipped",
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-1", "host-1", 32768),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-2", "large", 32768, 0), // different host
			},
			want: phaseWant{
				annotations: map[string]string{"slot-1": ""},
			},
		},
		{
			name: "exact fit — candidate remaining equals slot spec",
			// slot spec=24576; candidate remaining=24576 → exact fit
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-1", "host-1", 24576),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-1", "medium", 24576, 0),
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-1": "vm-a"},
				remainingMB:  map[string]uint64{"host-1/vm-a": 0},
				updatedSlots: map[string]uint64{"slot-1": 24576},
			},
		},
		{
			name: "largest-fitting candidate picked among multiple",
			// slot spec=24576; candidates desc: 32768, 24576, 16384
			// 32768 > 24576 — skip; 24576 <= 24576 — pick (largest that fits)
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-1", "host-1", 24576),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-large", "host-1", "large", 32768, 0),
				paygCandidate("vm-exact", "host-1", "medium", 24576, 0),
				paygCandidate("vm-small", "host-1", "small", 16384, 0),
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-1": "vm-exact"},
				remainingMB:  map[string]uint64{"host-1/vm-exact": 0, "host-1/vm-large": 32768, "host-1/vm-small": 16384},
				updatedSlots: map[string]uint64{"slot-1": 24576},
			},
		},
		{
			name: "all candidates larger than slot — fallback to smallest; committedMB capped to specMB",
			// slot spec=8192; candidates desc: 32768, 16384 — none fit; fallback=16384 (smallest/last)
			// committedMB = min(16384, 8192) = 8192
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-1", "host-1", 8192),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-large", "host-1", "large", 32768, 0),
				paygCandidate("vm-medium", "host-1", "medium", 16384, 0),
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-1": "vm-medium"},
				remainingMB:  map[string]uint64{"host-1/vm-medium": 16384 - 8192, "host-1/vm-large": 32768},
				updatedSlots: map[string]uint64{"slot-1": 8192},
			},
		},
		{
			name: "partially-allocated candidate — only remaining portion committed",
			// slot spec=32768; vm-a has 32768 total but 16384 already allocated → 16384 remaining
			// 16384 <= 32768 → fits; committedMB = min(16384, 32768) = 16384
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-1", "host-1", 32768),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-1", "large", 32768, 16384),
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-1": "vm-a"},
				remainingMB:  map[string]uint64{"host-1/vm-a": 0},
				updatedSlots: map[string]uint64{"slot-1": 16384},
			},
		},
		{
			name: "largest-spec slot processed first; shared candidate depleted",
			// emptySlots pre-sorted desc by spec: slot-big (32768) then slot-small (16384)
			// one candidate vm-a with 24576 remaining
			// slot-big: 24576 <= 32768 → fits; commits 24576; vm-a depleted
			// slot-small: no candidates remaining → skipped
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-big", "host-1", 32768),
				emptyReservation("slot-small", "host-1", 16384),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-1", "medium", 24576, 0),
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-big": "vm-a", "slot-small": ""},
				remainingMB:  map[string]uint64{"host-1/vm-a": 0},
				updatedSlots: map[string]uint64{"slot-big": 24576},
			},
		},
		{
			name: "zero-remaining candidate skipped",
			// vm-zero is fully allocated (remaining = 0); selectLocalCandidate excludes it
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-1", "host-1", 32768),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-zero", "host-1", "large", 32768, 32768), // allocatedMB == totalMB
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-1": ""},
				updatedSlots: map[string]uint64{},
			},
		},
		{
			name: "annotation already holds candidate — debit applied, counted as progress",
			// slot-1 annotation already set to vm-a. Selecting vm-a again must still debit
			// the candidate and count the slot (patched=true).
			emptySlots: []*v1alpha1.Reservation{
				func() *v1alpha1.Reservation {
					r := emptyReservation("slot-1", "host-1", 32768)
					r.Annotations = map[string]string{v1alpha1.AnnotationCandidateAllocation: "vm-a"}
					return r
				}(),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-1", "large", 32768, 0),
			},
			want: phaseWant{
				annotations:  map[string]string{"slot-1": "vm-a"},
				remainingMB:  map[string]uint64{"host-1/vm-a": 0}, // fully debited
				updatedSlots: map[string]uint64{"slot-1": 32768},
			},
		},
		{
			name: "slot already annotated by prior phase — skipped",
			// slot-p1 was annotated by phase 1 (a partial slot, not in emptySlots). The bucket
			// separation is the guard: phase 2 iterates only emptySlots, so slot-p1 is never
			// re-processed. slot-empty-1 is a fresh empty slot that phase 2 handles normally.
			// partialSlots are passed as the first arg to runSlotPhaseTest (not emptySlots here);
			// we simulate the phase-1 result via updatedBefore.
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-empty-1", "host-1", 24576),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-1", "medium", 24576, 0),
			},
			updatedBefore: map[string]resource.Quantity{
				// slot-p1 was annotated by phase 1 (tracked in updatedSlotsAllocationResources)
				// but is NOT in emptySlots, so phase 2 never encounters it.
				"slot-p1": resource.MustParse("16Gi"),
			},
			want: phaseWant{
				// slot-p1 is not in emptySlots; phase 2 does not touch it.
				// slot-empty-1 is in emptySlots; phase 2 annotates it normally.
				annotations:  map[string]string{"slot-empty-1": "vm-a"},
				remainingMB:  map[string]uint64{"host-1/vm-a": 0},
				updatedSlots: map[string]uint64{"slot-empty-1": 24576},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runSlotPhaseTest(t,
				nil, // phase 2 does not use partialSlots for its own iteration
				tc.emptySlots,
				tc.candidates,
				tc.updatedBefore,
				func(ctx context.Context, p *slotImprovementPass) error {
					p.runPhase2FillSameHost(ctx)
					return nil
				},
				tc.want,
			)
		})
	}
}

// ============================================================================
// Tests: runPhase3GlobalRemapping
// ============================================================================

func TestRunPhase3GlobalRemapping(t *testing.T) {
	tests := []struct {
		name string

		// emptySlots is the pre-categorized empty-slot bucket (mirrors slotImprovementPass.emptySlots).
		emptySlots []*v1alpha1.Reservation
		// updatedBefore marks which emptySlots phase 2 already annotated.
		updatedBefore map[string]resource.Quantity
		candidates    []PAYGCandidate
		// partialSlots are also used to inject named slots for phase-specific setup.
		partialSlots []*v1alpha1.Reservation

		want phaseWant
	}{
		{
			name: "nil candidatesByHV — no-op",
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-stranded", "dead-host", 32768),
			},
			candidates: nil, // triggers nil guard
			want: phaseWant{
				survivingSlots: []string{"slot-stranded"},
			},
		},
		{
			name: "no stranded slots — all emptySlots already annotated by phase 2",
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-annotated", "host-1", 32768),
			},
			updatedBefore: map[string]resource.Quantity{
				"slot-annotated": resource.MustParse("32Gi"),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "host-2", "large", 32768, 0),
			},
			want: phaseWant{
				survivingSlots: []string{"slot-annotated"},
			},
		},
		{
			name: "single stranded slot + exact-fit candidate — delete and recreate on candidate host",
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-stranded", "dead-host", 32768),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "live-host", "large", 32768, 0),
			},
			want: phaseWant{
				deletedSlots: []string{"slot-stranded"},
				newSlots:     map[string]string{"live-host": "commitment-test-commit-uuid-"},
				remainingMB:  map[string]uint64{"live-host/vm-a": 0},
			},
		},
		{
			name: "fallback: all candidates smaller than slot — largest picked, committedMB capped to candidate remaining",
			// slotMB=32768; candidates ascending: 8192, 16384 — none >= 32768; fallback = last = 16384
			// committedMB = min(16384, 32768) = 16384
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-stranded", "dead-host", 32768),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-small", "hv-1", "small", 8192, 0),
				paygCandidate("vm-medium", "hv-1", "medium", 16384, 0),
			},
			want: phaseWant{
				deletedSlots:   []string{"slot-stranded"},
				newSlots:       map[string]string{"hv-1": "commitment-test-commit-uuid-"},
				newSlotsSizeMB: map[string]uint64{"hv-1": 16384}, // fallback picks vm-medium (largest)
				remainingMB:    map[string]uint64{"hv-1/vm-medium": 0, "hv-1/vm-small": 8192},
			},
		},
		{
			name: "depletion: two stranded slots, one candidate — first slot processed, second skipped",
			// emptySlots pre-sorted desc by spec; phase 3 re-sorts ascending: slot-small(8192) first
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-large", "dead-host", 32768),
				emptyReservation("slot-small", "dead-host", 8192),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-a", "live-host", "small", 8192, 0),
			},
			// slot-small sorted first (8192 < 32768); vm-a fits (8192 >= 8192); candidate depleted
			// slot-large: no candidates left → skipped
			want: phaseWant{
				deletedSlots:   []string{"slot-small"},
				survivingSlots: []string{"slot-large"},
				newSlots:       map[string]string{"live-host": "commitment-test-commit-uuid-"},
				remainingMB:    map[string]uint64{"live-host/vm-a": 0},
			},
		},
		{
			name: "smallest-fit: picks smallest candidate >= slotMB, not largest",
			// slotMB=16384; candidates ascending: 8192, 16384, 32768 — first >= 16384 is 16384
			emptySlots: []*v1alpha1.Reservation{
				emptyReservation("slot-stranded", "dead-host", 16384),
			},
			candidates: []PAYGCandidate{
				paygCandidate("vm-small", "hv-1", "small", 8192, 0),
				paygCandidate("vm-medium", "hv-1", "medium", 16384, 0),
				paygCandidate("vm-large", "hv-1", "large", 32768, 0),
			},
			want: phaseWant{
				deletedSlots:   []string{"slot-stranded"},
				newSlots:       map[string]string{"hv-1": "commitment-test-commit-uuid-"},
				newSlotsSizeMB: map[string]uint64{"hv-1": 16384}, // smallest-fit picks vm-medium (16384 >= 16384)
				remainingMB:    map[string]uint64{"hv-1/vm-medium": 0, "hv-1/vm-small": 8192, "hv-1/vm-large": 32768},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runSlotPhaseTest(t,
				tc.partialSlots,
				tc.emptySlots,
				tc.candidates,
				tc.updatedBefore,
				func(ctx context.Context, p *slotImprovementPass) error {
					return p.runPhase3GlobalRemapping(ctx)
				},
				tc.want,
			)
		})
	}
}
