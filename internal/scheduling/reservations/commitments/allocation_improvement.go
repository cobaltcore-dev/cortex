// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"
	"fmt"
	"sort"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	knowledge "github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
)

// slotImprovementPass holds shared state for one allocation improvement run.
// candidatesByHV is keyed HV-name → VMID → candidate, debited in place as phases commit VMs.
type slotImprovementPass struct {
	cr             *v1alpha1.CommittedResource
	k8sClient      client.Client
	scheme         *runtime.Scheme
	flavorGroup    knowledge.FlavorGroupFeature
	candidatesByHV map[string]map[string]PAYGCandidate // HV → VMID → candidate; nil when scan failed or AZ empty

	// Pre-sorted slot buckets
	partialSlots []v1alpha1.Reservation // sorted by remaining memory desc
	emptySlots   []v1alpha1.Reservation // sorted by spec memory desc

	updatedSlotsAllocationResources map[string]resource.Quantity // slot ID → added allocated primary (memory) resources
	annotator                       slotAnnotator
	logger                          logr.Logger
}

// improveSlotAllocations runs the three-phase allocation improvement pass over one CR's slots.
// Phases 1–2 only annotate (AnnotationCandidateAllocation); phase 3 is disruptive (delete/recreate).
func improveSlotAllocations(
	ctx context.Context,
	cr *v1alpha1.CommittedResource,
	k8sClient client.Client,
	scheme *runtime.Scheme,
	vmSource reservations.VMSource,
	logger logr.Logger,
) error {

	logger = logger.WithName("improve-cr-allocations")

	// Fetch the full slot set for this CR.
	var slotList v1alpha1.ReservationList
	if err := k8sClient.List(ctx, &slotList,
		client.MatchingLabels{v1alpha1.LabelReservationType: v1alpha1.ReservationTypeLabelCommittedResource},
		client.MatchingFields{idxReservationByCommitmentUUID: cr.Spec.CommitmentUUID},
	); err != nil {
		return fmt.Errorf("improveSlotAllocations: list slots: %w", err)
	}
	if len(slotList.Items) == 0 {
		return nil
	}

	// Fetch flavor group so slot sizes and VM memory can be compared.
	flavorGroups, err := knowledge.GetAllFlavorGroups(ctx, k8sClient, nil)
	if err != nil {
		return fmt.Errorf("improveSlotAllocations: flavor knowledge not ready: %w", err)
	}
	flavorGroup, ok := flavorGroups[cr.Spec.FlavorGroupName]
	if !ok {
		return fmt.Errorf("improveSlotAllocations: flavor group %q not found", cr.Spec.FlavorGroupName)
	}

	// Scan AZ for PAYG candidates once; result reused across phases 2 and 3.
	candidatesByHV, scanErr := ScanAZForPaygCandidates(
		ctx, k8sClient, vmSource,
		cr.Spec.AvailabilityZone, cr.Spec.ProjectID, flavorGroup,
	)
	if scanErr != nil {
		return fmt.Errorf("improveSlotAllocations: candidate scan: %w", scanErr)
	}

	// Re-index HV→slice into HV→VMID→candidate for O(1) lookup and in-place debit.
	var candidateIndex map[string]map[string]PAYGCandidate
	if candidatesByHV != nil {
		candidateIndex = make(map[string]map[string]PAYGCandidate, len(candidatesByHV))
		for hvName, candidates := range candidatesByHV {
			byVMID := make(map[string]PAYGCandidate, len(candidates))
			for _, c := range candidates {
				byVMID[c.VMID] = c
			}
			candidateIndex[hvName] = byVMID
		}
	}

	var totalCandidates int
	for _, byVMID := range candidateIndex {
		totalCandidates += len(byVMID)
	}

	// Categorize slots into buckets; each phase iterates its own pre-sorted list.
	partialSlots, emptySlots := categorizeAndSortSlots(slotList.Items)

	p := &slotImprovementPass{
		cr:                              cr,
		k8sClient:                       k8sClient,
		scheme:                          scheme,
		flavorGroup:                     flavorGroup,
		candidatesByHV:                  candidateIndex,
		partialSlots:                    partialSlots,
		emptySlots:                      emptySlots,
		updatedSlotsAllocationResources: make(map[string]resource.Quantity),
		annotator:                       slotAnnotator{k8sClient: k8sClient, logger: logger},
		logger:                          logger,
	}

	totalSlots := len(partialSlots) + len(emptySlots)

	var totalCapacityMB, alreadyAllocatedMB uint64
	for _, s := range slotList.Items {
		totalCapacityMB += slotSpecMB(s)
		alreadyAllocatedMB += slotAllocMB(s)
	}

	if totalSlots == 0 {
		return nil // all slots fully allocated; nothing to improve
	}

	n0 := len(p.updatedSlotsAllocationResources)
	p.runPhase1FillPartially(ctx)
	phase1 := len(p.updatedSlotsAllocationResources) - n0

	n1 := len(p.updatedSlotsAllocationResources)
	p.runPhase2FillSameHost(ctx)
	phase2 := len(p.updatedSlotsAllocationResources) - n1

	n2 := len(p.updatedSlotsAllocationResources)
	if err := p.runPhase3GlobalRemapping(ctx); err != nil {
		return err
	}
	phase3 := len(p.updatedSlotsAllocationResources) - n2

	var addedAllocatedMB uint64
	for _, q := range p.updatedSlotsAllocationResources {
		addedAllocatedMB += uint64(q.Value()) / (1024 * 1024) //nolint:gosec
	}

	coveragePct := func(allocMB, capMB uint64) string {
		if capMB == 0 {
			return "n/a"
		}
		return fmt.Sprintf("%.0f%%", 100*float64(allocMB)/float64(capMB))
	}
	logFn := logger.V(1).Info
	if len(p.updatedSlotsAllocationResources) > 0 {
		logFn = logger.Info
	}
	logFn("allocation improvement pass complete",
		"phase1AnnotatedSlots", phase1,
		"phase2AnnotatedSlots", phase2,
		"phase3RemappedSlots", phase3,
		"totalSlots", totalSlots,
		"paygCandidates", totalCandidates,
		"addedAllocatedMB", addedAllocatedMB,
		"coverageBefore", coveragePct(alreadyAllocatedMB, totalCapacityMB),
		"coverageAfter", coveragePct(alreadyAllocatedMB+addedAllocatedMB, totalCapacityMB))
	return nil
}

// runPhase1FillPartially fills partially-used slots: smallest candidate >= gap, fall back to largest.
func (p *slotImprovementPass) runPhase1FillPartially(ctx context.Context) {
	if p.candidatesByHV == nil {
		return
	}
	for i := range p.partialSlots {
		slot := &p.partialSlots[i]
		gapMB := slotGapMB(*slot)

		hvCandidates, ok := p.candidatesByHV[slot.Status.Host]
		if !ok || len(hvCandidates) == 0 {
			continue
		}

		committedMB, patched := p.annotator.annotateSlot(ctx, slot, hvCandidates, gapMB, true)
		if patched {
			p.updatedSlotsAllocationResources[slot.Name] = mbToQuantity(committedMB)
		}
	}
}

// runPhase2FillSameHost fills empty slots: largest candidate fitting the slot spec, fall back to smallest.
func (p *slotImprovementPass) runPhase2FillSameHost(ctx context.Context) {
	if p.candidatesByHV == nil {
		return // scan failed or no HVs in AZ; nothing to map
	}
	for i := range p.emptySlots {
		slot := &p.emptySlots[i]

		hvCandidates, ok := p.candidatesByHV[slot.Status.Host]
		if !ok || len(hvCandidates) == 0 {
			continue
		}

		committedMB, patched := p.annotator.annotateSlot(ctx, slot, hvCandidates, slotSpecMB(*slot), false)
		if patched {
			p.updatedSlotsAllocationResources[slot.Name] = mbToQuantity(committedMB)
		}
	}
}

// runPhase3GlobalRemapping deletes stranded slots (empty, phase 2 couldn't annotate) and recreates
// them on a PAYG-VM host. Destructive but safe: applyReservationState restores capacity next reconcile.
// Stranded slots smallest-first; selection: smallest candidate >= slotMB, fall back to largest.
func (p *slotImprovementPass) runPhase3GlobalRemapping(ctx context.Context) error {
	if p.candidatesByHV == nil {
		return nil // scan failed or no HVs in AZ; nothing to remap
	}

	// Stranded: empty slots phase 2 couldn't annotate.
	var strandedSlots []v1alpha1.Reservation
	for _, slot := range p.emptySlots {
		if _, annotated := p.updatedSlotsAllocationResources[slot.Name]; annotated {
			continue
		}
		strandedSlots = append(strandedSlots, slot)
	}
	if len(strandedSlots) == 0 {
		return nil
	}
	// Smallest stranded slots first.
	sort.Slice(strandedSlots, func(i, j int) bool {
		return slotSpecMB(strandedSlots[i]) < slotSpecMB(strandedSlots[j])
	})

	// Build a flat ascending candidate list across all HVs for cross-host selection.
	var allCandidates []PAYGCandidate
	for _, byVMID := range p.candidatesByHV {
		for _, c := range byVMID {
			if c.RemainingMemoryMB() > 0 {
				allCandidates = append(allCandidates, c)
			}
		}
	}
	sort.Slice(allCandidates, func(i, j int) bool {
		ri, rj := allCandidates[i].RemainingMemoryMB(), allCandidates[j].RemainingMemoryMB()
		if ri != rj {
			return ri < rj
		}
		return allCandidates[i].VMID < allCandidates[j].VMID
	})

	state, err := FromCommittedResource(*p.cr)
	if err != nil {
		return fmt.Errorf("phase 3: build commitment state: %w", err)
	}

	for _, slot := range strandedSlots {
		if len(allCandidates) == 0 {
			break
		}

		slotMB := slotSpecMB(slot)

		// Smallest candidate >= slotMB; fall back to largest.
		chosenIdx := len(allCandidates) - 1
		for i, c := range allCandidates {
			if c.RemainingMemoryMB() >= slotMB {
				chosenIdx = i
				break
			}
		}
		chosen := allCandidates[chosenIdx]

		committedMB := chosen.RemainingMemoryMB()
		if committedMB > slotMB {
			committedMB = slotMB
		}

		// Delete the stranded slot first; on error skip to avoid orphaned replacements.
		if err := p.k8sClient.Delete(ctx, &slot); client.IgnoreNotFound(err) != nil {
			p.logger.Error(err, "phase 3: failed to delete stranded slot", "slot", slot.Name)
			continue
		}

		// New slot is created without AnnotationCandidateAllocation; the host local annotator
		// will annotate it reactively once Status.Host is set by the CR reconciler.
		newSlot, err := newPaygSizedReservation(state, chosen, committedMB, chosen.RemainingCPUCores(), p.flavorGroup, "improvement-pass", p.cr, p.scheme)
		if err != nil {
			p.logger.Error(err, "phase 3: failed to build replacement slot", "slot", slot.Name)
			continue
		}
		if err := p.k8sClient.Create(ctx, newSlot); err != nil {
			p.logger.Error(err, "phase 3: failed to create replacement slot", "slot", newSlot.Name)
			continue
		}

		p.updatedSlotsAllocationResources[newSlot.Name] = mbToQuantity(committedMB)
		cpuQty := newSlot.Spec.Resources[hv1.ResourceCPU]
		committedCPU := cpuQty.Value()
		debitCandidate(p.candidatesByHV[chosen.HVName], chosen.VMID, committedMB, committedCPU)

		// Remove chosen from flat list; remaining can only shrink so the list stays sorted.
		allCandidates = append(allCandidates[:chosenIdx], allCandidates[chosenIdx+1:]...)

		p.logger.V(1).Info("phase 3: remapped stranded slot",
			"deleted", slot.Name, "created", newSlot.Name,
			"host", chosen.HVName, "vm", chosen.VMID,
			"slotMB", slotMB, "committedMB", committedMB)
	}
	return nil
}

// selectLocalCandidate picks the best candidate from hvCandidates for the given targetMB.
// ascending=true: smallest candidate >= targetMB; fallback largest.
// ascending=false: largest candidate <= targetMB; fallback smallest.
// Returns nil if hvCandidates is empty or all candidates have zero remaining memory.
func selectLocalCandidate(hvCandidates map[string]PAYGCandidate, targetMB uint64, ascending bool) (candidate *PAYGCandidate, committedMB uint64) {
	var candidates []PAYGCandidate
	for _, c := range hvCandidates {
		if c.RemainingMemoryMB() == 0 {
			continue
		}
		candidates = append(candidates, c)
	}
	if len(candidates) == 0 {
		return nil, 0
	}
	sort.Slice(candidates, func(i, j int) bool {
		ri, rj := candidates[i].RemainingMemoryMB(), candidates[j].RemainingMemoryMB()
		if ri != rj {
			if ascending {
				return ri < rj
			}
			return ri > rj
		}
		return candidates[i].VMID < candidates[j].VMID
	})
	chosenIdx := len(candidates) - 1
	if ascending {
		for i, c := range candidates {
			if c.RemainingMemoryMB() >= targetMB {
				chosenIdx = i
				break
			}
		}
	} else {
		for i, c := range candidates {
			if c.RemainingMemoryMB() <= targetMB {
				chosenIdx = i
				break
			}
		}
	}
	chosen := candidates[chosenIdx]
	committedMB = chosen.RemainingMemoryMB()
	if committedMB > targetMB {
		committedMB = targetMB
	}
	return &chosen, committedMB
}

// categorizeAndSortSlots splits placed slots into partially-allocated (gap desc) and empty
// (spec desc) buckets; slots without a Status.Host are skipped.
func categorizeAndSortSlots(slots []v1alpha1.Reservation) (partial, empty []v1alpha1.Reservation) {
	for _, slot := range slots {
		if slot.Status.Host == "" {
			continue
		}
		hasAlloc := slot.Status.CommittedResourceReservation != nil &&
			len(slot.Status.CommittedResourceReservation.Allocation) > 0
		if hasAlloc && slotGapMB(slot) > 0 {
			partial = append(partial, slot)
		} else if !hasAlloc {
			empty = append(empty, slot)
		}
	}
	sort.Slice(partial, func(i, j int) bool { return slotGapMB(partial[i]) > slotGapMB(partial[j]) })
	sort.Slice(empty, func(i, j int) bool { return slotSpecMB(empty[i]) > slotSpecMB(empty[j]) })
	return partial, empty
}

// slotSpecMB returns the slot's spec memory in MiB.
func slotSpecMB(slot v1alpha1.Reservation) uint64 {
	q, ok := slot.Spec.Resources[hv1.ResourceMemory]
	if !ok {
		return 0
	}
	return uint64(q.Value()) / (1024 * 1024) //nolint:gosec
}

// slotAllocMB returns the sum of confirmed allocation memory across all allocations in MiB.
func slotAllocMB(slot v1alpha1.Reservation) uint64 {
	if slot.Status.CommittedResourceReservation == nil {
		return 0
	}
	var total uint64
	for _, alloc := range slot.Status.CommittedResourceReservation.Allocation {
		q := alloc.Resources[hv1.ResourceMemory]
		total += uint64(q.Value()) / (1024 * 1024) //nolint:gosec
	}
	return total
}

// slotGapMB returns unused memory capacity (spec - alloc) in MiB, or 0 if fully allocated.
func slotGapMB(slot v1alpha1.Reservation) uint64 {
	spec, alloc := slotSpecMB(slot), slotAllocMB(slot)
	if alloc >= spec {
		return 0
	}
	return spec - alloc
}

// mbToQuantity converts a memory size in MB to a resource.Quantity in BinarySI.
func mbToQuantity(mb uint64) resource.Quantity {
	return *resource.NewQuantity(int64(mb)*1024*1024, resource.BinarySI) //nolint:gosec
}
