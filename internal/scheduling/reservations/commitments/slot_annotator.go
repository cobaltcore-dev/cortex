// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
)

// slotAnnotator annotates one CR slot with a best-fit co-located PAYG candidate, debiting the
// candidate's remaining capacity so it is not reused within a pass. Shared by both passes.
type slotAnnotator struct {
	k8sClient client.Client
	logger    logr.Logger
}

// annotateSlot selects the best candidate and patches AnnotationCandidateAllocation.
// ascending=true picks the smallest candidate covering targetMB; false the largest fitting within it.
// A fresh patch debits committedMB and returns patched=true; an already-held annotation is a no-op
// (patched=false, not debited). Patch errors are logged and swallowed.
func (a slotAnnotator) annotateSlot(
	ctx context.Context,
	slot *v1alpha1.Reservation,
	hvCandidates map[string]PAYGCandidate,
	targetMB uint64,
	ascending bool,
) (committedMB uint64, patched bool) {

	chosen, committedMB := selectLocalCandidate(hvCandidates, targetMB, ascending)
	if chosen == nil {
		return 0, false
	}

	if slot.Annotations[v1alpha1.AnnotationCandidateAllocation] == chosen.VMID {
		a.logger.V(1).Info("slot annotation already holds candidate, skipping patch",
			"slot", slot.Name, "vm", chosen.VMID)
		return committedMB, false
	}

	old := slot.DeepCopy()
	if slot.Annotations == nil {
		slot.Annotations = make(map[string]string)
	}
	slot.Annotations[v1alpha1.AnnotationCandidateAllocation] = chosen.VMID
	if err := a.k8sClient.Patch(ctx, slot, client.MergeFrom(old)); client.IgnoreNotFound(err) != nil {
		a.logger.Error(err, "failed to patch slot annotation", "slot", slot.Name, "vm", chosen.VMID)
		return 0, false
	}

	debitCandidate(hvCandidates, chosen.VMID, committedMB, 0)
	a.logger.Info("annotated slot with candidate",
		"slot", slot.Name, "vm", chosen.VMID, "targetMB", targetMB, "committedMB", committedMB)
	return committedMB, true
}

// debitCandidate marks committedMB of memory (and committedCPU of CPU, when > 0) as allocated on
// the candidate in place, reducing its RemainingMemoryMB/RemainingCPUCores for later selections
// within the same pass. No-op when vmID is absent from candidates. Shared by slotAnnotator and
// the improvement pass's phase 3.
func debitCandidate(candidates map[string]PAYGCandidate, vmID string, committedMB uint64, committedCPU int64) {
	c, ok := candidates[vmID]
	if !ok {
		return
	}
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
	candidates[vmID] = c
}
