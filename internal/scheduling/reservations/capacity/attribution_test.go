// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package capacity

import (
	"reflect"
	"testing"
)

// occ is a tiny builder for the group→host→resource occupied map used by SplitWithFloor,
// keeping the test tables readable. Reuses flavor()/host()/GiB from split_test.go.
func occ(entries map[string]map[string]map[string]int64) map[string]map[string]map[string]int64 {
	return entries
}

func TestSplitWithFloor(t *testing.T) {
	tests := []struct {
		name     string
		groups   []GroupInput
		hosts    map[string]HostState
		occupied map[string]map[string]map[string]int64
		wantSlot map[string]int64
		wantMem  map[string]int64 // optional; zero entry means "don't check"
	}{
		{
			name:     "non-shared host: group gets its full available (occupied + all free)",
			groups:   []GroupInput{{Name: "a", FlavorResources: flavor(2*GiB, 2), CandidateHosts: []string{"h1"}}},
			hosts:    map[string]HostState{"h1": host(8*GiB, 8)},
			occupied: occ(map[string]map[string]map[string]int64{"a": {"h1": flavor(2*GiB, 2)}}),
			wantSlot: map[string]int64{"a": 4},
			wantMem:  map[string]int64{"a": 8 * GiB},
		},
		{
			name: "shared host: running floor is pinned, free split round-robin",
			groups: []GroupInput{
				{Name: "a", FlavorResources: flavor(2*GiB, 2), CandidateHosts: []string{"h1"}},
				{Name: "b", FlavorResources: flavor(2*GiB, 2), CandidateHosts: []string{"h1"}},
			},
			hosts:    map[string]HostState{"h1": host(10*GiB, 10)},
			occupied: occ(map[string]map[string]map[string]int64{"a": {"h1": flavor(6*GiB, 6)}}),
			// available 10/10, a pins 6/6 → free 4/4 = 2 contested slots, one each (a sorts first).
			wantSlot: map[string]int64{"a": 4, "b": 1},
			wantMem:  map[string]int64{"a": 8 * GiB, "b": 2 * GiB},
		},
		{
			name:     "occupied exceeds available: free floored at 0, no negative capacity",
			groups:   []GroupInput{{Name: "a", FlavorResources: flavor(2*GiB, 2), CandidateHosts: []string{"h1"}}},
			hosts:    map[string]HostState{"h1": host(4*GiB, 4)},
			occupied: occ(map[string]map[string]map[string]int64{"a": {"h1": flavor(6*GiB, 6)}}),
			wantSlot: map[string]int64{"a": 3},
			wantMem:  map[string]int64{"a": 6 * GiB},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SplitWithFloor(tc.groups, tc.hosts, tc.occupied)
			for g, want := range tc.wantSlot {
				if got[g].Slots != want {
					t.Errorf("group %q: Slots = %d, want %d", g, got[g].Slots, want)
				}
			}
			for g, want := range tc.wantMem {
				if want != 0 && got[g].Resources[ResourceMemory] != want {
					t.Errorf("group %q: Memory = %d, want %d", g, got[g].Resources[ResourceMemory], want)
				}
			}
		})
	}
}

// TestSplitWithFloor_InvariantNeverBelowOccupied asserts the capacity≥usage invariant:
// a group's attributed capacity is never less than what it already occupies, no matter how
// the free remainder is divided.
func TestSplitWithFloor_InvariantNeverBelowOccupied(t *testing.T) {
	groups := []GroupInput{
		{Name: "a", FlavorResources: flavor(2*GiB, 2), CandidateHosts: []string{"h1"}},
		{Name: "b", FlavorResources: flavor(4*GiB, 4), CandidateHosts: []string{"h1"}},
	}
	hosts := map[string]HostState{"h1": host(16*GiB, 16)}
	occupied := occ(map[string]map[string]map[string]int64{
		"a": {"h1": flavor(5*GiB, 5)}, // not slot-aligned on purpose
		"b": {"h1": flavor(4*GiB, 4)},
	})
	got := SplitWithFloor(groups, hosts, occupied)
	for _, g := range groups {
		occMem := occupied[g.Name]["h1"][ResourceMemory]
		occCores := occupied[g.Name]["h1"][ResourceCores]
		if got[g.Name].Resources[ResourceMemory] < occMem {
			t.Errorf("group %q: memory %d below occupied floor %d", g.Name, got[g.Name].Resources[ResourceMemory], occMem)
		}
		if got[g.Name].Resources[ResourceCores] < occCores {
			t.Errorf("group %q: cores %d below occupied floor %d", g.Name, got[g.Name].Resources[ResourceCores], occCores)
		}
		wantFloorSlots := flavorSlots(map[string]int64{ResourceMemory: occMem, ResourceCores: occCores}, g.FlavorResources[ResourceMemory], g.FlavorResources[ResourceCores])
		if got[g.Name].Slots < wantFloorSlots {
			t.Errorf("group %q: slots %d below occupied-floor slots %d", g.Name, got[g.Name].Slots, wantFloorSlots)
		}
	}
}

func TestSplitWithFloor_Deterministic(t *testing.T) {
	groups := []GroupInput{
		{Name: "a", FlavorResources: flavor(2*GiB, 2), CandidateHosts: []string{"h1", "h2"}},
		{Name: "b", FlavorResources: flavor(2*GiB, 2), CandidateHosts: []string{"h1", "h2"}},
	}
	hosts := map[string]HostState{"h1": host(8*GiB, 8), "h2": host(8*GiB, 8)}
	occupied := occ(map[string]map[string]map[string]int64{"a": {"h1": flavor(2*GiB, 2)}})
	first := SplitWithFloor(groups, hosts, occupied)
	for range 10 {
		got := SplitWithFloor(groups, hosts, occupied)
		if !reflect.DeepEqual(got, first) {
			t.Fatalf("non-deterministic output:\nfirst = %v\ngot   = %v", first, got)
		}
	}
}
