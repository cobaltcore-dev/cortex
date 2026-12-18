// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"fmt"
	"strings"
	"time"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
)

// computeStatusSummary produces a compact human-readable summary of the committed resource's
// current state for the kubectl wide view.
//
// Format: {reason}[( diff)] [· {N} VM[s]] [· exp in {duration}|no expiry]
func computeStatusSummary(spec v1alpha1.CommittedResourceSpec, status v1alpha1.CommittedResourceStatus, now time.Time) string {
	cond := meta.FindStatusCondition(status.Conditions, v1alpha1.CommittedResourceConditionReady)
	if cond == nil {
		return ""
	}
	reason := cond.Reason

	var parts []string

	// Reason with optional spec-vs-acceptedSpec diff.
	if diff := buildSpecDiff(spec, status.AcceptedSpec); diff != "" {
		parts = append(parts, fmt.Sprintf("%s (%s)", reason, diff))
	} else {
		parts = append(parts, reason)
	}

	// Include the condition message when it carries failure detail:
	// - Always for Rejected (the terminal rejection reason).
	// - For Reserving, only when it's a failure being retried — skip the
	//   generic "waiting for reservation placement" which adds nothing beyond the reason.
	msg := cond.Message
	showMsg := msg != "" && msg != "waiting for reservation placement" &&
		(reason == v1alpha1.CommittedResourceReasonRejected || reason == v1alpha1.CommittedResourceReasonReserving)
	if showMsg {
		if len(msg) > 80 {
			msg = msg[:77] + "..."
		}
		parts = append(parts, msg)
	}

	// VM count and used memory — only meaningful once placement is accepted.
	if reason == v1alpha1.CommittedResourceReasonAccepted {
		// Billing perspective: assigned VMs and memory utilisation ratio.
		billing := "billing: "
		n := 0
		if status.Billing != nil {
			n = len(status.Billing.AssignedInstances)
		}
		if n == 1 {
			billing += "1 VM"
		} else {
			billing += fmt.Sprintf("%d VMs", n)
		}
		if status.Billing != nil {
			if used, ok := status.Billing.UsedResources["memory"]; ok && spec.Amount.Value() > 0 {
				billing += fmt.Sprintf(" %d%% allocated", 100*used.Value()/spec.Amount.Value())
			}
		}
		parts = append(parts, billing)
	}

	// Scheduling perspective: slot placement and confirmed allocation ratio.
	// Shown during both Reserving (placement in progress) and Accepted.
	if reason == v1alpha1.CommittedResourceReasonAccepted || reason == v1alpha1.CommittedResourceReasonReserving {
		if s := status.Scheduling; s != nil && s.TotalSlots > 0 {
			scheduling := fmt.Sprintf("scheduling: %d/%d slots", s.ReadySlots, s.TotalSlots)
			if used, ok := s.UsedResources["memory"]; ok && spec.Amount.Value() > 0 {
				scheduling += fmt.Sprintf(" %d%% allocated", 100*used.Value()/spec.Amount.Value())
			}
			parts = append(parts, scheduling)
		}
	}

	// Expiry — omit for Rejected (CR is terminal, expiry irrelevant).
	if reason != v1alpha1.CommittedResourceReasonRejected {
		if spec.EndTime == nil {
			parts = append(parts, "no expiry")
		} else if remaining := spec.EndTime.Sub(now); remaining <= 0 {
			parts = append(parts, "expired")
		} else {
			parts = append(parts, "exp in "+formatRemaining(remaining))
		}
	}

	return strings.Join(parts, " · ")
}

// buildSpecDiff returns a semicolon-separated list of placement-relevant field changes
// between spec and the last accepted spec.
func buildSpecDiff(spec v1alpha1.CommittedResourceSpec, accepted *v1alpha1.CommittedResourceSpec) string {
	if accepted == nil {
		return ""
	}
	var diffs []string
	if spec.Amount.Cmp(accepted.Amount) != 0 {
		diffs = append(diffs, fmt.Sprintf("amount %s→%s", accepted.Amount.String(), spec.Amount.String()))
	}
	if spec.FlavorGroupName != accepted.FlavorGroupName {
		diffs = append(diffs, fmt.Sprintf("fg %s→%s", accepted.FlavorGroupName, spec.FlavorGroupName))
	}
	if spec.AvailabilityZone != accepted.AvailabilityZone {
		diffs = append(diffs, fmt.Sprintf("az %s→%s", accepted.AvailabilityZone, spec.AvailabilityZone))
	}
	if spec.ResourceType != accepted.ResourceType {
		diffs = append(diffs, fmt.Sprintf("type %s→%s", accepted.ResourceType, spec.ResourceType))
	}
	return strings.Join(diffs, "; ")
}

// computeAllocationSummary produces a compact human-readable summary of a slot's current allocation
// for the kubectl wide view.
//
// Format: "N VMs · cpu:X · mem:YGi · Z% mem"
// Returns "" when allocation is empty.
func computeAllocationSummary(allocation map[string]v1alpha1.CommittedResourceAllocation, slotMem resource.Quantity) string {
	if len(allocation) == 0 {
		return ""
	}

	var totalCPU, totalMem resource.Quantity
	for _, alloc := range allocation {
		if q, ok := alloc.Resources[hv1.ResourceCPU]; ok {
			totalCPU.Add(q)
		}
		if q, ok := alloc.Resources[hv1.ResourceMemory]; ok {
			totalMem.Add(q)
		}
	}

	vmWord := "VMs"
	if len(allocation) == 1 {
		vmWord = "VM"
	}

	parts := []string{
		fmt.Sprintf("%d %s", len(allocation), vmWord),
		"cpu:" + totalCPU.String(),
		"mem:" + totalMem.String(),
	}

	if slotMem.Value() > 0 {
		pct := 100 * totalMem.Value() / slotMem.Value()
		parts = append(parts, fmt.Sprintf("%d%% mem", pct))
	}

	return strings.Join(parts, " · ")
}

// formatRemaining formats a positive duration as a compact two-unit string,
// scaling from days down to seconds based on magnitude.
func formatRemaining(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		m := int(d.Minutes())
		s := int(d.Seconds()) - m*60
		return fmt.Sprintf("%dm %ds", m, s)
	}
	if d < 24*time.Hour {
		h := int(d.Hours())
		m := int(d.Minutes()) - h*60
		return fmt.Sprintf("%dh %dm", h, m)
	}
	days := int(d.Hours()) / 24
	h := int(d.Hours()) - days*24
	return fmt.Sprintf("%dd %dh", days, h)
}
