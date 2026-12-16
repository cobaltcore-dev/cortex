// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package capacity

// Attributed is the capacity a split credits to one flavor group: the capacity it already
// owns (pinned) plus its fair share of the contested free remainder, expressed both as raw
// resources (memory bytes, cores) and as the derived smallest-flavor slot count.
//
// Slots is the binding-resource slot count of Resources (min over memory and cores) — the
// instance capacity. The report renders from this: _instances = Slots for every group;
// _ram/_cores = Slots for fixed-ratio groups (floored), raw Resources for variable-ratio
// groups. See docs/03-reservations-and-inventory/07-capacity-reporting.md.
type Attributed struct {
	Slots     int64
	Resources map[string]int64
}

// SplitWithFloor divides each host's available capacity across the groups eligible for it,
// guaranteeing the capacity ≥ usage invariant (usage = PAYG running + committed): a group's
// attribution never falls below what it already occupies.
//
// Capacity a group already owns on a host — occupied[group][host] = running + committed-unused
// — is PINNED to that group and never contested. Only the free remainder
//
//	free(h) = available(h) − Σ_g occupied(g, h)   (floored at 0)
//
// is handed to the round-robin split. Each group's attribution is its pinned occupied capacity
// plus its round-robin share of free, so no fairness tilt can push it below its running +
// committed. `hosts[h].Remaining` must already be available(h) = total(h) − failover(h); the
// caller excludes failover before calling (failover is out of service, not contestable).
func SplitWithFloor(
	groups []GroupInput,
	hosts map[string]HostState,
	occupied map[string]map[string]map[string]int64,
) map[string]Attributed {

	// free(h) = available(h) − Σ_g occupied(g, h), floored at 0 per resource.
	free := make(map[string]HostState, len(hosts))
	for name, hs := range hosts {
		rem := make(map[string]int64, len(hs.Remaining))
		for r, v := range hs.Remaining {
			rem[r] = v
		}
		for _, byHost := range occupied {
			for r, v := range byHost[name] {
				rem[r] -= v
			}
		}
		for r, v := range rem {
			if v < 0 {
				rem[r] = 0
			}
		}
		free[name] = HostState{Remaining: rem}
	}

	// Round-robin only the contested free capacity, reusing the existing core.
	states := initGroupStates(groups, free)
	freeHostRes := copyHostResources(free)
	allocateRoundRobin(states, freeHostRes)
	contested := collectExclusiveResources(states) // group → resource → assignedCount × footprint

	result := make(map[string]Attributed, len(groups))
	for _, g := range groups {
		res := map[string]int64{ResourceMemory: 0, ResourceCores: 0}
		// Pinned occupied, summed over the group's hosts.
		for _, hostRes := range occupied[g.Name] {
			for r, v := range hostRes {
				res[r] += v
			}
		}
		// Plus the contested share won by the round-robin.
		for r, v := range contested[g.Name] {
			res[r] += v
		}
		result[g.Name] = Attributed{
			Slots:     flavorSlots(res, g.FlavorResources[ResourceMemory], g.FlavorResources[ResourceCores]),
			Resources: res,
		}
	}
	return result
}
