// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"
	"fmt"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	knowledge "github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
)

// hostAllocationPass holds shared state for one reactive host-local annotation run.
// Mirrors slotImprovementPass but scoped to a single host and multiple CRs/projects.
type hostAllocationPass struct {
	k8sClient client.Client
	vmSource  reservations.VMSource
	hvName    string
	hv        *hv1.Hypervisor
	az        string
	logger    logr.Logger

	flavorGroups       map[string]knowledge.FlavorGroupFeature
	allocatedResources map[string]map[hv1.ResourceName]resource.Quantity

	// vmsByProject caches ListVMsByProject results to avoid one call per slot.
	vmsByProject map[string][]reservations.VM
	// candidatesByProject caches filterPaygCandidates results keyed "projectID/resourceGroup",
	// debited in place as slots are annotated (in-pass dedup).
	candidatesByProject map[string]map[string]PAYGCandidate

	annotator slotAnnotator
}

// runHostLocalAnnotationPass runs the allocation improvement logic scoped to a single host.
// Returns the number of slots freshly annotated this pass, whether any slots were skipped due
// to the per-project limit, and any error. coverageBeforePct/coverageAfterPct are memory-based
// percentages: allocation ratio before the pass, and the estimated ratio after (treating annotated
// slot spec capacity as pending allocation).
func runHostLocalAnnotationPass(
	ctx context.Context,
	k8sClient client.Client,
	vmSource reservations.VMSource,
	hvName string,
	hv *hv1.Hypervisor,
	slots []v1alpha1.Reservation,
	logger logr.Logger,
) (annotated int, skipped bool, coverageBeforePct, coverageAfterPct int, err error) {

	az := hv.Labels["topology.kubernetes.io/zone"]
	if az == "" {
		return 0, false, 0, 0, nil
	}

	// Filter to placed CR slots on this host only.
	var crSlots []v1alpha1.Reservation
	for _, s := range slots {
		if s.Spec.Type != v1alpha1.ReservationTypeCommittedResource ||
			s.Spec.CommittedResourceReservation == nil ||
			s.Status.Host != hvName {
			continue
		}
		crSlots = append(crSlots, s)
	}
	if len(crSlots) == 0 {
		return 0, false, 0, 0, nil
	}

	var totalCapMB, allocBeforeMB uint64
	for _, s := range crSlots {
		totalCapMB += slotSpecMB(s)
		allocBeforeMB += slotAllocMB(s)
	}

	allocatedResources, err := buildAllocatedResourcesMap(ctx, k8sClient, az)
	if err != nil {
		return 0, false, 0, 0, fmt.Errorf("runHostLocalAnnotationPass: build allocated resources: %w", err)
	}
	flavorGroups, err := knowledge.GetAllFlavorGroups(ctx, k8sClient, nil)
	if err != nil {
		return 0, false, 0, 0, fmt.Errorf("runHostLocalAnnotationPass: flavor knowledge not ready: %w", err)
	}

	p := &hostAllocationPass{
		k8sClient:           k8sClient,
		vmSource:            vmSource,
		hvName:              hvName,
		hv:                  hv,
		az:                  az,
		logger:              logger,
		flavorGroups:        flavorGroups,
		allocatedResources:  allocatedResources,
		vmsByProject:        make(map[string][]reservations.VM),
		candidatesByProject: make(map[string]map[string]PAYGCandidate),
		annotator:           slotAnnotator{k8sClient: k8sClient, logger: logger},
	}
	var annotatedCapMB uint64
	annotated, skipped, annotatedCapMB, err = p.run(ctx, crSlots)
	if totalCapMB > 0 {
		coverageBeforePct = int(allocBeforeMB * 100 / totalCapMB)                   //nolint:gosec
		coverageAfterPct = int((allocBeforeMB + annotatedCapMB) * 100 / totalCapMB) //nolint:gosec
	}
	return annotated, skipped, coverageBeforePct, coverageAfterPct, err
}

// run categorizes the host's CR slots and fills them: partially-allocated slots first (closing
// their remaining gap with the smallest fitting VM), then empty slots (largest fitting VM).
// At most one slot per project is annotated per call; any additional slots for the same project
// are skipped and the second return value is true so the caller can requeue.
func (p *hostAllocationPass) run(ctx context.Context, slots []v1alpha1.Reservation) (annotated int, skipped bool, annotatedCapMB uint64, err error) {
	partialSlots, emptySlots := categorizeAndSortSlots(slots)

	annotatedPerProject := map[string]int{}
	// Partial slots first: smallest fitting candidate.
	for i := range partialSlots {
		projectID := partialSlots[i].Spec.CommittedResourceReservation.ProjectID
		if annotatedPerProject[projectID] >= 1 {
			skipped = true
			continue
		}
		patched, fillErr := p.fillSlot(ctx, &partialSlots[i], true)
		if fillErr != nil {
			return annotated, skipped, annotatedCapMB, fillErr
		}
		if patched {
			annotated++
			annotatedCapMB += slotSpecMB(partialSlots[i])
			annotatedPerProject[projectID]++
		}
	}
	// Then empty slots: largest fitting candidate.
	for i := range emptySlots {
		projectID := emptySlots[i].Spec.CommittedResourceReservation.ProjectID
		if annotatedPerProject[projectID] >= 1 {
			skipped = true
			continue
		}
		patched, fillErr := p.fillSlot(ctx, &emptySlots[i], false)
		if fillErr != nil {
			return annotated, skipped, annotatedCapMB, fillErr
		}
		if patched {
			annotated++
			annotatedCapMB += slotSpecMB(emptySlots[i])
			annotatedPerProject[projectID]++
		}
	}
	return annotated, skipped, annotatedCapMB, nil
}

// candidatesForSlot returns the host-local PAYG candidate map for the slot's project and resource
// group, cached per pass and debited in place by the annotator as slots fill.
func (p *hostAllocationPass) candidatesForSlot(ctx context.Context, slot *v1alpha1.Reservation) (map[string]PAYGCandidate, error) {
	spec := slot.Spec.CommittedResourceReservation
	cacheKey := spec.ProjectID + "/" + spec.ResourceGroup

	if cached, ok := p.candidatesByProject[cacheKey]; ok {
		return cached, nil
	}

	flavorGroup, ok := p.flavorGroups[spec.ResourceGroup]
	if !ok {
		p.candidatesByProject[cacheKey] = nil
		return nil, nil
	}

	if _, fetched := p.vmsByProject[spec.ProjectID]; !fetched {
		vms, err := p.vmSource.ListVMsByProject(ctx, spec.ProjectID)
		if err != nil {
			return nil, fmt.Errorf("candidatesForSlot: list VMs for project %s: %w", spec.ProjectID, err)
		}
		p.vmsByProject[spec.ProjectID] = vms
	}

	var hostVMs []reservations.VM
	for _, vm := range p.vmsByProject[spec.ProjectID] {
		if vm.CurrentHypervisor == p.hvName {
			hostVMs = append(hostVMs, vm)
		}
	}

	raw := filterPaygCandidates(p.hvName, p.hv, hostVMs, flavorGroup, p.allocatedResources)
	byVMID := make(map[string]PAYGCandidate, len(raw))
	for _, c := range raw {
		byVMID[c.VMID] = c
	}
	p.candidatesByProject[cacheKey] = byVMID
	return byVMID, nil
}

// fillSlot picks the best host-local candidate and annotates the slot.
// patched is false when nothing changed (see annotateSlot).
func (p *hostAllocationPass) fillSlot(ctx context.Context, slot *v1alpha1.Reservation, ascending bool) (bool, error) {
	candidates, err := p.candidatesForSlot(ctx, slot)
	if err != nil {
		return false, err
	}

	targetMB := slotSpecMB(*slot)
	if ascending {
		targetMB = slotGapMB(*slot)
	}

	_, patched := p.annotator.annotateSlot(ctx, slot, candidates, targetMB, ascending)
	return patched, nil
}
