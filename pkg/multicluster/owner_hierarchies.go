// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package multicluster

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// validateOwnerHierarchies checks that every declared owner hierarchy is
// internally consistent and that each dependent kind routes to exactly the same
// cluster(s) as all of its owners. Kubernetes garbage collection does not honour
// cross-cluster owner references, so a dependent and its owners must share an
// identical routing topology: the same home fallback and the same set of remote
// apiservers (by host and routing labels). resolveGVK reports whether a
// formatted GVK string is registered in the home scheme (mirroring the
// home/remote GVK checks InitFromConf applies elsewhere) and whether it is a
// list kind according to the scheme.
func validateOwnerHierarchies(conf ClientConfig, resolveGVK func(string) (isList, ok bool)) error {
	seen := make(map[string]bool, len(conf.OwnerHierarchies))
	for _, h := range conf.OwnerHierarchies {
		dep := h.GVK
		if dep == "" {
			return errors.New("owner hierarchy has an empty gvk")
		}
		if seen[dep] {
			return fmt.Errorf("owner hierarchy for gvk %s is declared more than once", dep)
		}
		seen[dep] = true
		if len(h.OwnedBy) == 0 {
			return fmt.Errorf("owner hierarchy for gvk %s has no ownedBy entries", dep)
		}
		isList, ok := resolveGVK(dep)
		if !ok {
			return fmt.Errorf("owner hierarchy gvk %s is not registered in the home scheme", dep)
		}
		if isList {
			return fmt.Errorf("owner hierarchy gvk %s must be an object kind, not a list kind", dep)
		}
		depTopo := topologyForGVK(conf, dep)
		if depTopo.empty() {
			return fmt.Errorf("owner hierarchy gvk %s is not configured in home or any remote cluster", dep)
		}
		if err := validateListCompanion(conf, dep, depTopo); err != nil {
			return err
		}
		ownerSeen := make(map[string]bool, len(h.OwnedBy))
		for _, owner := range h.OwnedBy {
			if owner == "" {
				return fmt.Errorf("owner hierarchy for gvk %s has an empty ownedBy entry", dep)
			}
			if owner == dep {
				return fmt.Errorf("owner hierarchy for gvk %s cannot list itself as an owner", dep)
			}
			if ownerSeen[owner] {
				return fmt.Errorf("owner hierarchy for gvk %s lists owner %s more than once", dep, owner)
			}
			ownerSeen[owner] = true
			isList, ok := resolveGVK(owner)
			if !ok {
				return fmt.Errorf("owner %s of gvk %s is not registered in the home scheme", owner, dep)
			}
			if isList {
				return fmt.Errorf("owner %s of gvk %s must be an object kind, not a list kind", owner, dep)
			}
			ownerTopo := topologyForGVK(conf, owner)
			if ownerTopo.empty() {
				return fmt.Errorf("owner %s of gvk %s is not configured in home or any remote cluster", owner, dep)
			}
			if !depTopo.equal(ownerTopo) {
				return fmt.Errorf(
					"owner hierarchy conflict: dependent %s (%s) and owner %s (%s) must reside in the "+
						"same cluster(s), but route differently; configure both for the same home/remote apiservers",
					dep, depTopo, owner, ownerTopo)
			}
			if err := validateListCompanion(conf, owner, ownerTopo); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateListCompanion ensures that when the list kind companion of gvk is also
// configured, it routes identically to the object kind. Writes route by the
// object kind while reads (Get/List) fan out over the list kind, so a mismatch
// would make the write path and the read path disagree on which cluster owns the
// object — exactly the kind of drift that breaks owner-reference assumptions.
func validateListCompanion(conf ClientConfig, gvk string, objTopo routeTopology) error {
	listTopo := topologyForGVK(conf, gvk+"List")
	if listTopo.empty() {
		return nil
	}
	if !objTopo.equal(listTopo) {
		return fmt.Errorf(
			"routing conflict: %s (%s) and its list kind %sList (%s) must route to the same cluster(s)",
			gvk, objTopo, gvk, listTopo)
	}
	return nil
}

// routeTopology is the set of clusters a GVK is served by, derived from the
// client config: whether the home cluster serves it, plus a canonical, sorted
// list of remote apiserver keys (host and routing labels).
type routeTopology struct {
	home    bool
	remotes []string
}

// topologyForGVK computes the routing topology of a formatted GVK string from
// the client config.
func topologyForGVK(conf ClientConfig, gvk string) routeTopology {
	var t routeTopology
	for _, g := range conf.APIServers.Home.GVKs {
		if g == gvk {
			t.home = true
			break
		}
	}
	for _, r := range conf.APIServers.Remotes {
		for _, g := range r.GVKs {
			if g == gvk {
				t.remotes = append(t.remotes, remoteKey(r))
				break
			}
		}
	}
	sort.Strings(t.remotes)
	return t
}

// remoteKey builds a canonical, comparable key for a remote apiserver from its
// host and routing labels, so two remotes compare equal iff they target the same
// apiserver with the same routing labels.
func remoteKey(r RemoteConfig) string {
	keys := make([]string, 0, len(r.Labels))
	for k := range r.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+r.Labels[k])
	}
	return r.Host + "|" + strings.Join(parts, ",")
}

func (t routeTopology) empty() bool {
	return !t.home && len(t.remotes) == 0
}

func (t routeTopology) equal(o routeTopology) bool {
	if t.home != o.home || len(t.remotes) != len(o.remotes) {
		return false
	}
	for i := range t.remotes {
		if t.remotes[i] != o.remotes[i] {
			return false
		}
	}
	return true
}

// String renders the topology for error messages.
func (t routeTopology) String() string {
	loc := "remotes=[" + strings.Join(t.remotes, " ") + "]"
	if t.home {
		return "home+" + loc
	}
	return loc
}
