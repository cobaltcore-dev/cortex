// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package capacity

import (
	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	knowledge "github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
	capacitypkg "github.com/cobaltcore-dev/cortex/pkg/capacity"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// This file builds the per-host inputs to SplitWithFloor, implementing the capacity-reporting
// model in docs/03-reservations-and-inventory/07-capacity-reporting.md:
//
//	available(h)   = total(h) − failover(h)
//	occupied(g, h) = running(g, h) + committedUnused(g, h)
//
// Only failover is removed from the installed total; running and committed-unused are pinned per
// group as `occupied` (the capacity ≥ usage floor). Committed is never subtracted from the total.

// FailoverCountedTypes is the set of reservation types whose blocked capacity is treated as
// failover and excluded from reported capacity (hardware held out of service for evacuation).
// Today only the deprecated flavor-group Failover type counts; FailoverHost is deliberately
// ignored while the failover model transitions from slots to whole hosts. Flipping this set to
// include FailoverHost is the only change needed to switch models.
var FailoverCountedTypes = map[v1alpha1.ReservationType]bool{
	v1alpha1.ReservationTypeFailover: true,
}

// availableByHost returns available(h) = total(h) − failover(h) per host: installed
// (empty-datacenter) EffectiveCapacity minus the capacity blocked by failover reservations
// (FailoverCountedTypes). Running workload and committed reservations are NOT subtracted here —
// they are pinned per group as occupied (see runningByGroupHost / committedUnusedByGroupHost) and
// handed to SplitWithFloor. Keyed memory/cores, floored at 0.
func availableByHost(hvByName map[string]hv1.Hypervisor, reservationList []v1alpha1.Reservation) map[string]HostState {
	failoverByHost := make(map[string]map[string]int64)
	for i := range reservationList {
		res := &reservationList[i]
		if !FailoverCountedTypes[res.Spec.Type] {
			continue
		}
		host := reservationHost(res)
		if host == "" {
			continue
		}
		blocked := capacitypkg.ReservationEffectivelyBlockedCapacity(*res)
		if failoverByHost[host] == nil {
			failoverByHost[host] = map[string]int64{}
		}
		failoverByHost[host][ResourceMemory] += qtyValue(blocked, hv1.ResourceMemory)
		failoverByHost[host][ResourceCores] += qtyValue(blocked, hv1.ResourceCPU)
	}

	result := make(map[string]HostState, len(hvByName))
	for name, hv := range hvByName {
		eff := hv.Status.EffectiveCapacity
		if eff == nil {
			eff = hv.Status.Capacity
		}
		rem := map[string]int64{
			ResourceMemory: qtyValue(eff, hv1.ResourceMemory) - failoverByHost[name][ResourceMemory],
			ResourceCores:  qtyValue(eff, hv1.ResourceCPU) - failoverByHost[name][ResourceCores],
		}
		for r, v := range rem {
			if v < 0 {
				rem[r] = 0
			}
		}
		result[name] = HostState{Remaining: rem}
	}
	return result
}

// runningByGroupHost aggregates running VM consumption per (group, host), sized by flavor spec
// (matching computeVMUsage). VMs whose flavor is not in any group are ignored.
func runningByGroupHost(vms []reservations.VM, flavorGroups map[string]knowledge.FlavorGroupFeature) map[string]map[string]map[string]int64 {
	toGroup, memBytes, vcpus := flavorLookup(flavorGroups)
	out := make(map[string]map[string]map[string]int64)
	for _, vm := range vms {
		group, ok := toGroup[vm.FlavorName]
		if !ok || vm.CurrentHypervisor == "" {
			continue
		}
		addGroupHostRes(out, group, vm.CurrentHypervisor, memBytes[vm.FlavorName], vcpus[vm.FlavorName])
	}
	return out
}

// committedUnusedByGroupHost aggregates the UNFILLED portion of committed reservations per
// (group, host). ReservationEffectivelyBlockedCapacity returns the committed slot minus the
// workload already confirmed in it, so the part already running is not double-counted with
// runningByGroupHost.
func committedUnusedByGroupHost(reservationList []v1alpha1.Reservation, flavorGroups map[string]knowledge.FlavorGroupFeature) map[string]map[string]map[string]int64 {
	toGroup, _, _ := flavorLookup(flavorGroups)
	out := make(map[string]map[string]map[string]int64)
	for i := range reservationList {
		res := &reservationList[i]
		if res.Spec.Type != v1alpha1.ReservationTypeCommittedResource {
			continue
		}
		host := reservationHost(res)
		if host == "" {
			continue
		}
		group, ok := resolveReservationGroup(res, flavorGroups, toGroup)
		if !ok {
			continue
		}
		blocked := capacitypkg.ReservationEffectivelyBlockedCapacity(*res)
		addGroupHostRes(out, group, host, qtyValue(blocked, hv1.ResourceMemory), qtyValue(blocked, hv1.ResourceCPU))
	}
	return out
}

// mergeOccupied sums several group→host→resource maps into one occupied map.
func mergeOccupied(sources ...map[string]map[string]map[string]int64) map[string]map[string]map[string]int64 {
	out := make(map[string]map[string]map[string]int64)
	for _, src := range sources {
		for group, byHost := range src {
			for host, res := range byHost {
				addGroupHostRes(out, group, host, res[ResourceMemory], res[ResourceCores])
			}
		}
	}
	return out
}

// reservationHost returns the host a reservation is placed on (Status.Host, falling back to the
// desired Spec.TargetHost), or "" if unplaced.
func reservationHost(res *v1alpha1.Reservation) string {
	if res.Status.Host != "" {
		return res.Status.Host
	}
	return res.Spec.TargetHost
}

func flavorLookup(flavorGroups map[string]knowledge.FlavorGroupFeature) (toGroup map[string]string, memBytes, vcpus map[string]int64) {
	toGroup = make(map[string]string)
	memBytes = make(map[string]int64)
	vcpus = make(map[string]int64)
	for name, gd := range flavorGroups {
		for _, f := range gd.Flavors {
			toGroup[f.Name] = name
			memBytes[f.Name] = int64(f.MemoryMB) * 1024 * 1024 //nolint:gosec // flavor memory bounded by specs
			vcpus[f.Name] = int64(f.VCPUs)                     //nolint:gosec // vCPUs bounded by specs
		}
	}
	return toGroup, memBytes, vcpus
}

func qtyValue(m map[hv1.ResourceName]resource.Quantity, key hv1.ResourceName) int64 {
	if q, ok := m[key]; ok {
		return q.Value()
	}
	return 0
}

func addGroupHostRes(dst map[string]map[string]map[string]int64, group, host string, memV, coresV int64) {
	if dst[group] == nil {
		dst[group] = make(map[string]map[string]int64)
	}
	if dst[group][host] == nil {
		dst[group][host] = map[string]int64{ResourceMemory: 0, ResourceCores: 0}
	}
	dst[group][host][ResourceMemory] += memV
	dst[group][host][ResourceCores] += coresV
}

// toAttributedCapacity converts a split result into the CRD status type (memory as BinarySI
// bytes, cores as DecimalSI count).
func toAttributedCapacity(a Attributed) v1alpha1.AttributedCapacity {
	return v1alpha1.AttributedCapacity{
		Slots: a.Slots,
		Resources: map[string]resource.Quantity{
			ResourceMemory: *resource.NewQuantity(a.Resources[ResourceMemory], resource.BinarySI),
			ResourceCores:  *resource.NewQuantity(a.Resources[ResourceCores], resource.DecimalSI),
		},
	}
}
