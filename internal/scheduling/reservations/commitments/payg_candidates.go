// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"
	"sort"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PAYGCandidate is a PAYG VM that has remaining (fully or partially unallocated) capacity
// suitable for absorption into a reservation slot.
type PAYGCandidate struct {
	VMID       string
	HVName     string
	MemoryMB   uint64 // total VM memory from flavor
	CPUCores   int64  // total VM CPU cores from flavor
	FlavorName string // exact flavor of the VM — used directly as the slot ResourceName

	// AllocatedResources is the sum of resources already confirmed in any CR Reservation
	// Status.Allocation for this VM UUID across all slots in the AZ.
	AllocatedResources map[hv1.ResourceName]resource.Quantity
}

// RemainingCPUCores returns CPU cores not yet committed: CPUCores minus whatever is already
// confirmed in AllocatedResources. Returns CPUCores when AllocatedResources is empty.
func (c PAYGCandidate) RemainingCPUCores() int64 {
	if len(c.AllocatedResources) == 0 {
		return c.CPUCores
	}
	allocQty, ok := c.AllocatedResources[hv1.ResourceCPU]
	if !ok {
		return c.CPUCores
	}
	remaining := c.CPUCores - allocQty.Value()
	if remaining < 0 {
		return 0
	}
	return remaining
}

// RemainingMemoryMB returns the uncovered memory in MB: MemoryMB minus whatever is already
// confirmed in AllocatedResources. Returns MemoryMB when AllocatedResources is empty.
// Always > 0 for any candidate returned by filterPaygCandidates.
func (c PAYGCandidate) RemainingMemoryMB() uint64 {
	if len(c.AllocatedResources) == 0 {
		return c.MemoryMB
	}
	allocQty, ok := c.AllocatedResources[hv1.ResourceMemory]
	if !ok {
		return c.MemoryMB
	}
	allocMB := uint64(allocQty.Value()) / (1024 * 1024) //nolint:gosec // bounded by physical memory
	if allocMB >= c.MemoryMB {
		return 0
	}
	return c.MemoryMB - allocMB
}

// ScanAZForPaygCandidates returns PAYG VMs with remaining capacity across all HVs in az,
// grouped by HV name. Includes partially-consumed VMs (RemainingMemoryMB() < MemoryMB).
func ScanAZForPaygCandidates(
	ctx context.Context,
	k8sClient client.Client,
	vmSource reservations.VMSource,
	az string,
	projectID string,
	flavorGroup compute.FlavorGroupFeature,
) (map[string][]PAYGCandidate, error) {

	var hvList hv1.HypervisorList
	if err := k8sClient.List(ctx, &hvList, client.MatchingLabels{"topology.kubernetes.io/zone": az}); err != nil {
		return nil, err
	}
	azHVs := make(map[string]*hv1.Hypervisor, len(hvList.Items))
	for i := range hvList.Items {
		azHVs[hvList.Items[i].Name] = &hvList.Items[i]
	}
	if len(azHVs) == 0 {
		return nil, nil
	}

	// One cache scan: build a map of VM UUID → already-allocated resources from any CR Reservation.
	allocatedResources, err := buildAllocatedResourcesMap(ctx, k8sClient, az)
	if err != nil {
		return nil, err
	}

	projectVMs, err := vmSource.ListVMsByProject(ctx, projectID)
	if err != nil {
		return nil, err
	}

	vmsByHV := make(map[string][]reservations.VM, len(azHVs))
	for _, vm := range projectVMs {
		if _, inAZ := azHVs[vm.CurrentHypervisor]; inAZ {
			vmsByHV[vm.CurrentHypervisor] = append(vmsByHV[vm.CurrentHypervisor], vm)
		}
	}

	result := make(map[string][]PAYGCandidate)
	for hvName, hv := range azHVs {
		candidates := filterPaygCandidates(hvName, hv, vmsByHV[hvName], flavorGroup, allocatedResources)
		if len(candidates) > 0 {
			result[hvName] = candidates
		}
	}
	return result, nil
}

// buildAllocatedResourcesMap lists CR Reservations in az and returns a map of
// VM UUID → resources already confirmed across all CR Reservation Status.Allocation entries.
// A VM appearing in multiple slots (different CRs, same project) has its contributions summed.
func buildAllocatedResourcesMap(ctx context.Context, k8sClient client.Client, az string) (map[string]map[hv1.ResourceName]resource.Quantity, error) {
	var resList v1alpha1.ReservationList
	if err := k8sClient.List(ctx, &resList,
		client.MatchingLabels{v1alpha1.LabelReservationType: v1alpha1.ReservationTypeLabelCommittedResource},
	); err != nil {
		return nil, err
	}
	allocated := make(map[string]map[hv1.ResourceName]resource.Quantity)
	for _, res := range resList.Items {
		if res.Spec.AvailabilityZone != az {
			continue
		}
		if res.Status.CommittedResourceReservation == nil {
			continue
		}
		for vmUUID, alloc := range res.Status.CommittedResourceReservation.Allocation {
			if allocated[vmUUID] == nil {
				allocated[vmUUID] = make(map[hv1.ResourceName]resource.Quantity)
			}
			for resType, qty := range alloc.Resources {
				existing := allocated[vmUUID][resType]
				existing.Add(qty)
				allocated[vmUUID][resType] = existing
			}
		}
	}
	return allocated, nil
}

// filterPaygCandidates returns PAYG VMs with remaining capacity from a pre-fetched list for one HV.
// vms must already be filtered to hvName by the caller.
// allocatedResources maps VM UUID → resources already confirmed in any CR Reservation.Status.Allocation.
// VMs fully consumed (RemainingMemoryMB() == 0) are excluded; partially consumed VMs are included
// with AllocatedResources set.
func filterPaygCandidates(
	hvName string,
	hv *hv1.Hypervisor,
	vms []reservations.VM,
	flavorGroup compute.FlavorGroupFeature,
	allocatedResources map[string]map[hv1.ResourceName]resource.Quantity,
) []PAYGCandidate {

	if len(vms) == 0 {
		return nil
	}

	// Build set of active instance UUIDs from the HV CRD for physical-presence check.
	activeOnHV := make(map[string]bool, len(hv.Status.Instances))
	for _, inst := range hv.Status.Instances {
		if inst.Active {
			activeOnHV[inst.ID] = true
		}
	}

	// Build set of flavor names in the group and their CPU core counts.
	flavorNames := make(map[string]uint64, len(flavorGroup.Flavors))
	flavorCPUs := make(map[string]int64, len(flavorGroup.Flavors))
	for _, f := range flavorGroup.Flavors {
		flavorNames[f.Name] = f.MemoryMB
		flavorCPUs[f.Name] = int64(f.VCPUs) //nolint:gosec
	}

	var candidates []PAYGCandidate
	for _, vm := range vms {
		memMB, inGroup := flavorNames[vm.FlavorName]
		if !inGroup {
			continue
		}
		if !activeOnHV[vm.UUID] {
			continue
		}

		c := PAYGCandidate{
			VMID:               vm.UUID,
			HVName:             hvName,
			MemoryMB:           memMB,
			CPUCores:           flavorCPUs[vm.FlavorName],
			FlavorName:         vm.FlavorName,
			AllocatedResources: allocatedResources[vm.UUID], // nil for unallocated VMs
		}
		if c.RemainingMemoryMB() == 0 {
			continue // fully consumed on memory
		}
		candidates = append(candidates, c)
	}

	sortCandidatesDesc(candidates)
	return candidates
}

// sortCandidatesDesc sorts candidates descending by remaining memory, with UUID as a stable tie-break.
func sortCandidatesDesc(candidates []PAYGCandidate) {
	sort.Slice(candidates, func(i, j int) bool {
		ri, rj := candidates[i].RemainingMemoryMB(), candidates[j].RemainingMemoryMB()
		if ri != rj {
			return ri > rj
		}
		return candidates[i].VMID < candidates[j].VMID
	})
}
