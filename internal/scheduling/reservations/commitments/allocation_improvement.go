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
// candidatesByHV is keyed HV-name → VMID → candidate. Phases update AllocatedResources
// on candidates in-place as VMs are committed.
// Slot buckets are pre-categorized and pre-sorted by improveSlotAllocations so each
// phase can iterate its own list without filtering or sorting.
type slotImprovementPass struct {
	cr             *v1alpha1.CommittedResource
	k8sClient      client.Client
	scheme         *runtime.Scheme
	flavorGroup    knowledge.FlavorGroupFeature
	candidatesByHV map[string]map[string]PAYGCandidate // HV → VMID → candidate; nil when scan failed or AZ empty

	// Pre-sorted slot buckets
	partialSlots []v1alpha1.Reservation // sorted by remaining memory desc
	emptySlots   []v1alpha1.Reservation // sorted by spec memory desc
	allSlots     []v1alpha1.Reservation // full slot list (all three categories); used by phase 3 for GetNextSlotIndex

	updatedSlotsAllocationResources map[string]resource.Quantity // slot ID → added allocated primary (memory) resources
	logger                          logr.Logger
}

// improveSlotAllocations runs a three-phase allocation improvement pass over the full
// slot set for one CR. Called as part of regular reconciliation of committed resources.
//
// Phase 1 — annotate partially-used slots with best-fitting co-located project VMs -> fill gaps of partially used slots
// Phase 2 — annotate fully-unallocated slots with host-local PAYG candidates -> try to fill idle slots with local VMs
// Phase 3 — global PAYG remapping: delete stranded slots, merge them if necessary, recreate on hosts with PAYG VM.
//
// Phases 1 and 2 only write annotations (AnnotationCandidateAllocation); they never
// move or delete slots. Phase 3 is disruptive but only touches idle (unallocated) capacity.
//
// TODO: discuss if this logic should be a separate reconciler rather than inline in reconcileCommitted, to decouple improvement from acceptance.
func improveSlotAllocations(
	ctx context.Context,
	cr *v1alpha1.CommittedResource,
	k8sClient client.Client,
	scheme *runtime.Scheme,
	vmSource reservations.VMSource,
	logger logr.Logger,
) (uint64, error) {

	logger = logger.WithName("improve-cr-allocations").WithValues("cr", cr.Name)

	// Fetch the full slot set for this CR.
	var slotList v1alpha1.ReservationList
	if err := k8sClient.List(ctx, &slotList,
		client.MatchingLabels{v1alpha1.LabelReservationType: v1alpha1.ReservationTypeLabelCommittedResource},
		client.MatchingFields{idxReservationByCommitmentUUID: cr.Spec.CommitmentUUID},
	); err != nil {
		return 0, fmt.Errorf("improveSlotAllocations: list slots: %w", err)
	}
	if len(slotList.Items) == 0 {
		return 0, nil
	}

	// Fetch flavor group so slot sizes and VM memory can be compared.
	flavorGroups, err := knowledge.GetAllFlavorGroups(ctx, k8sClient, nil)
	if err != nil {
		return 0, fmt.Errorf("improveSlotAllocations: flavor knowledge not ready: %w", err)
	}
	flavorGroup, ok := flavorGroups[cr.Spec.FlavorGroupName]
	if !ok {
		return 0, fmt.Errorf("improveSlotAllocations: flavor group %q not found", cr.Spec.FlavorGroupName)
	}

	// Scan AZ for PAYG candidates once; result reused across phases 2 and 3.
	candidatesByHV, scanErr := ScanAZForPaygCandidates(
		ctx, k8sClient, vmSource,
		cr.Spec.AvailabilityZone, cr.Spec.ProjectID, flavorGroup,
	)
	if scanErr != nil {
		return 0, fmt.Errorf("improveSlotAllocations: candidate scan: %w", scanErr)
	}

	// Re-index HV→slice into HV→VMID→candidate for O(1) lookup and in-place
	// AllocatedResources mutation as phases commit VMs.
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
	var partialSlots, emptySlots []v1alpha1.Reservation
	for _, slot := range slotList.Items {
		if slot.Status.Host == "" {
			continue
		}
		hasAlloc := slot.Status.CommittedResourceReservation != nil &&
			len(slot.Status.CommittedResourceReservation.Allocation) > 0
		if hasAlloc && slotGapMB(slot) > 0 {
			partialSlots = append(partialSlots, slot)
		} else if !hasAlloc {
			emptySlots = append(emptySlots, slot)
		}
	}
	partialGaps := make([]uint64, len(partialSlots))
	for i, s := range partialSlots {
		partialGaps[i] = slotGapMB(s)
	}
	sort.Slice(partialSlots, func(i, j int) bool { return partialGaps[i] > partialGaps[j] })
	emptySpecs := make([]uint64, len(emptySlots))
	for i, s := range emptySlots {
		emptySpecs[i] = slotSpecMB(s)
	}
	sort.Slice(emptySlots, func(i, j int) bool { return emptySpecs[i] > emptySpecs[j] })

	p := &slotImprovementPass{
		cr:                              cr,
		k8sClient:                       k8sClient,
		scheme:                          scheme,
		flavorGroup:                     flavorGroup,
		candidatesByHV:                  candidateIndex,
		allSlots:                        slotList.Items,
		partialSlots:                    partialSlots,
		emptySlots:                      emptySlots,
		updatedSlotsAllocationResources: make(map[string]resource.Quantity),
		logger:                          logger,
	}

	totalSlots := len(partialSlots) + len(emptySlots)

	var totalCapacityMB, alreadyAllocatedMB uint64
	for _, s := range slotList.Items {
		totalCapacityMB += slotSpecMB(s)
		alreadyAllocatedMB += slotAllocMB(s)
	}

	if totalSlots == 0 {
		return alreadyAllocatedMB, nil // all slots fully allocated; nothing to improve
	}

	if err := p.runPhase1FillPartially(ctx); err != nil {
		return 0, err
	}
	if err := p.runPhase2FillSameHost(ctx); err != nil {
		return 0, err
	}
	if err := p.runPhase3GlobalRemapping(ctx); err != nil {
		return 0, err
	}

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
		"annotatedSlots", len(p.updatedSlotsAllocationResources),
		"totalSlots", totalSlots,
		"paygCandidates", totalCandidates,
		"addedAllocatedMB", addedAllocatedMB,
		"coverageBefore", coveragePct(alreadyAllocatedMB, totalCapacityMB),
		"coverageAfter", coveragePct(alreadyAllocatedMB+addedAllocatedMB, totalCapacityMB))
	return alreadyAllocatedMB + addedAllocatedMB, nil
}

// runPhase1FillPartially annotates partially-used slots with the best-fitting co-located project VM.
// A slot is partial when confirmed allocation covers less memory than its spec.
// Slots arrive pre-sorted by gap desc; candidates are sorted asc by remaining.
// Selection: smallest candidate >= gap; fall back to largest if none fits.
func (p *slotImprovementPass) runPhase1FillPartially(ctx context.Context) error {
	if p.candidatesByHV == nil {
		return nil
	}
	for _, slot := range p.partialSlots {
		gapMB := slotGapMB(slot)

		hvCandidates, ok := p.candidatesByHV[slot.Status.Host]
		if !ok || len(hvCandidates) == 0 {
			continue
		}

		var requiredCPU int64
		if cpuQ, ok := slot.Spec.Resources[hv1.ResourceCPU]; ok {
			requiredCPU = cpuQ.Value()
		}

		chosen, committedMB := selectLocalCandidate(hvCandidates, gapMB, true, requiredCPU)
		if chosen == nil {
			continue
		}

		// Skip if annotation already holds this candidate — the patch would be a no-op and
		// reconcileAllocations would not be re-triggered, so counting it as progress is wrong.
		if slot.Annotations[v1alpha1.AnnotationCandidateAllocation] == chosen.VMID {
			p.logger.V(1).Info("phase 1: annotation already holds candidate, skipping",
				"slot", slot.Name, "vm", chosen.VMID)
			continue
		}

		// Patch annotation so reconcileAllocations can confirm the VM.
		old := slot.DeepCopy()
		if slot.Annotations == nil {
			slot.Annotations = make(map[string]string)
		}
		slot.Annotations[v1alpha1.AnnotationCandidateAllocation] = chosen.VMID
		if err := p.k8sClient.Patch(ctx, &slot, client.MergeFrom(old)); client.IgnoreNotFound(err) != nil {
			p.logger.Error(err, "phase 1: failed to patch slot annotation",
				"slot", slot.Name, "vm", chosen.VMID)
			continue
		}

		// Patch succeeded: mark VM as partially committed so later iterations see reduced remaining.
		p.recordCandidateCommitment(chosen.HVName, chosen.VMID, committedMB, requiredCPU)
		p.updatedSlotsAllocationResources[slot.Name] = mbToQuantity(committedMB)

		p.logger.V(1).Info("phase 1: annotated partial slot",
			"slot", slot.Name, "host", slot.Status.Host,
			"vm", chosen.VMID, "gapMB", gapMB, "committedMB", committedMB)
	}
	return nil
}

// runPhase2FillSameHost annotates fully-unallocated slots with the best-fitting host-local PAYG candidate.
// A slot is empty when it has no confirmed allocation. Slots arrive pre-sorted by spec memory desc.
// Selection: largest candidate whose remaining fits within the slot spec; fall back to smallest if none fit.
func (p *slotImprovementPass) runPhase2FillSameHost(ctx context.Context) error {
	if p.candidatesByHV == nil {
		return nil // scan failed or no HVs in AZ; nothing to map
	}
	for _, slot := range p.emptySlots {
		hvCandidates, ok := p.candidatesByHV[slot.Status.Host]
		if !ok || len(hvCandidates) == 0 {
			continue
		}

		specMB := slotSpecMB(slot)

		var requiredCPU int64
		if cpuQ, ok := slot.Spec.Resources[hv1.ResourceCPU]; ok {
			requiredCPU = cpuQ.Value()
		}

		chosen, committedMB := selectLocalCandidate(hvCandidates, specMB, false, requiredCPU)
		if chosen == nil {
			continue
		}

		// Skip if annotation already holds this candidate — the patch would be a no-op and
		// reconcileAllocations would not be re-triggered, so counting it as progress is wrong.
		if slot.Annotations[v1alpha1.AnnotationCandidateAllocation] == chosen.VMID {
			p.logger.V(1).Info("phase 2: annotation already holds candidate, skipping",
				"slot", slot.Name, "vm", chosen.VMID)
			continue
		}

		// Patch annotation so reconcileAllocations can confirm the VM.
		old := slot.DeepCopy()
		if slot.Annotations == nil {
			slot.Annotations = make(map[string]string)
		}
		slot.Annotations[v1alpha1.AnnotationCandidateAllocation] = chosen.VMID
		if err := p.k8sClient.Patch(ctx, &slot, client.MergeFrom(old)); client.IgnoreNotFound(err) != nil {
			p.logger.Error(err, "phase 2: failed to patch slot annotation",
				"slot", slot.Name, "vm", chosen.VMID)
			continue
		}

		// Patch succeeded: mark VM as committed so later iterations see reduced remaining.
		p.recordCandidateCommitment(chosen.HVName, chosen.VMID, committedMB, requiredCPU)
		p.updatedSlotsAllocationResources[slot.Name] = mbToQuantity(committedMB)

		p.logger.V(1).Info("phase 2: annotated empty slot",
			"slot", slot.Name, "host", slot.Status.Host,
			"vm", chosen.VMID, "specMB", specMB, "committedMB", committedMB)
	}
	return nil
}

// runPhase3GlobalRemapping deletes stranded slots (empty, not annotated by phase 2) and
// recreates them on a PAYG-VM host, annotating each with AnnotationCandidateAllocation.
// Destructive but safe: applyReservationState restores missing capacity on the next reconcile.
// Stranded slots consumed smallest-first; selection: smallest candidate >= slotMB, fall back to largest.
func (p *slotImprovementPass) runPhase3GlobalRemapping(ctx context.Context) error {
	if p.candidatesByHV == nil {
		return nil // scan failed or no HVs in AZ; nothing to remap
	}

	// Collect stranded slots: empty slots phase 2 could not annotate (no local candidate).
	var strandedSlots []v1alpha1.Reservation
	var strandedPoolMB uint64
	for _, slot := range p.emptySlots {
		if _, annotated := p.updatedSlotsAllocationResources[slot.Name]; annotated {
			continue
		}
		strandedSlots = append(strandedSlots, slot)
		strandedPoolMB += slotSpecMB(slot)
	}
	if len(strandedSlots) == 0 {
		return nil
	}
	// Smallest stranded slots first (ascending) to prefer filling smallest gaps.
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

	// All slots the pass knows about, used for unique slot index generation.
	allSlots := append([]v1alpha1.Reservation(nil), p.allSlots...)

	for _, slot := range strandedSlots {
		if len(allCandidates) == 0 || strandedPoolMB == 0 {
			break
		}

		slotMB := slotSpecMB(slot)

		var requiredCPU int64
		if cpuQ, ok := slot.Spec.Resources[hv1.ResourceCPU]; ok {
			requiredCPU = cpuQ.Value()
		}

		// Smallest candidate >= slotMB that also satisfies the CPU gate; fall back to largest.
		chosenIdx := -1
		for i := len(allCandidates) - 1; i >= 0; i-- {
			if requiredCPU == 0 || allCandidates[i].RemainingCPUCores() >= requiredCPU {
				chosenIdx = i // track largest eligible as fallback
				break
			}
		}
		for i, c := range allCandidates {
			if requiredCPU > 0 && c.RemainingCPUCores() < requiredCPU {
				continue
			}
			if c.RemainingMemoryMB() >= slotMB {
				chosenIdx = i
				break
			}
		}
		if chosenIdx < 0 {
			p.logger.V(1).Info("phase 3: no eligible candidate for stranded slot (CPU gate)",
				"slot", slot.Name, "slotMB", slotMB, "requiredCPU", requiredCPU)
			continue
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

		slotIndex := GetNextSlotIndex(allSlots)
		newSlot, err := newPaygReservation(state, slotIndex, chosen, committedMB, p.flavorGroup, "improvement-pass", p.cr, p.scheme)
		if err != nil {
			p.logger.Error(err, "phase 3: failed to build replacement slot", "slot", slot.Name)
			continue
		}
		if err := p.k8sClient.Create(ctx, newSlot); err != nil {
			p.logger.Error(err, "phase 3: failed to create replacement slot", "slot", newSlot.Name)
			continue
		}

		// Track new slot so GetNextSlotIndex won't reuse its index.
		allSlots = append(allSlots, *newSlot)
		p.updatedSlotsAllocationResources[newSlot.Name] = mbToQuantity(committedMB)
		p.recordCandidateCommitment(chosen.HVName, chosen.VMID, committedMB, requiredCPU)

		// Remove chosen from flat list; remaining can only shrink so the list stays sorted.
		allCandidates = append(allCandidates[:chosenIdx], allCandidates[chosenIdx+1:]...)
		strandedPoolMB -= slotMB

		p.logger.V(1).Info("phase 3: remapped stranded slot",
			"deleted", slot.Name, "created", newSlot.Name,
			"host", chosen.HVName, "vm", chosen.VMID,
			"slotMB", slotMB, "committedMB", committedMB)
	}
	return nil
}

// recordCandidateCommitment marks committedMB of VM memory and committedCPU of CPU as allocated
// in the candidate index, so subsequent iterations within the same pass see reduced remaining capacity.
func (p *slotImprovementPass) recordCandidateCommitment(hvName, vmID string, committedMB uint64, committedCPU int64) {
	c := p.candidatesByHV[hvName][vmID]
	if c.AllocatedResources == nil {
		c.AllocatedResources = make(map[hv1.ResourceName]resource.Quantity)
	}
	q := c.AllocatedResources[hv1.ResourceMemory]
	q.Add(mbToQuantity(committedMB))
	c.AllocatedResources[hv1.ResourceMemory] = q
	if committedCPU > 0 {
		cpuQ := c.AllocatedResources[hv1.ResourceCPU]
		cpuQ.Add(*resource.NewQuantity(committedCPU, resource.DecimalSI))
		c.AllocatedResources[hv1.ResourceCPU] = cpuQ
	}
	p.candidatesByHV[hvName][vmID] = c
}

// selectLocalCandidate picks the best candidate from hvCandidates for the given targetMB.
// ascending=true: smallest candidate >= targetMB; fallback largest.
// ascending=false: largest candidate <= targetMB; fallback smallest.
// requiredCPU: if > 0, only candidates with RemainingCPUCores() >= requiredCPU are eligible.
// Returns nil if hvCandidates is empty, all candidates have zero remaining, or none satisfy the CPU gate.
func selectLocalCandidate(hvCandidates map[string]PAYGCandidate, targetMB uint64, ascending bool, requiredCPU int64) (candidate *PAYGCandidate, committedMB uint64) {
	var candidates []PAYGCandidate
	for _, c := range hvCandidates {
		if c.RemainingMemoryMB() == 0 {
			continue
		}
		if requiredCPU > 0 && c.RemainingCPUCores() < requiredCPU {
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
