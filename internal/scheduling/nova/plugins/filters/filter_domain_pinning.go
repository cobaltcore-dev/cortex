// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package filters

import (
	"context"
	"errors"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/cobaltcore-dev/cortex/api/external/nova"
	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/lib"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
)

// Label on the Hypervisor CRD carrying the Gardener worker pool name. The
// hypervisor operator copies it from the Node.
const defaultDomainPinningGroupLabel = "worker.garden.sapcloud.io/group"

type FilterDomainPinningStepOpts struct {
	// Maps a domain name to the set of Gardener worker pools (values of the
	// groupLabel on the Hypervisor CRD) that the domain may be scheduled on. A
	// domain present in this map is restricted to hypervisors in its pools.
	// Hypervisors in any pool listed here are isolated: no domain outside the
	// map may use them.
	DomainGroups map[string][]string `json:"domainGroups"`
	// Hypervisor label holding the worker pool name. Defaults to
	// worker.garden.sapcloud.io/group.
	GroupLabel string `json:"groupLabel"`
	// Deprecated: use DomainGroups. Hostnames change when nodes are replaced.
	// Must not be set together with DomainGroups.
	//
	// Maps a domain name to the set of hypervisors (by their Hypervisor CRD
	// name, which equals the compute host name) that the domain may be scheduled
	// on. Hypervisors listed here are isolated from all other domains.
	DomainHypervisors map[string][]string `json:"domainHypervisors"`
}

func (opts FilterDomainPinningStepOpts) Validate() error {
	// An empty mapping is allowed: the step is then a noop. This lets the step
	// stay in the pipeline unconditionally and be activated via config only.
	if len(opts.DomainGroups) > 0 && len(opts.DomainHypervisors) > 0 {
		return errors.New("domainGroups and the deprecated domainHypervisors must not be set at the same time")
	}
	for domain, groups := range opts.DomainGroups {
		if len(groups) == 0 {
			return errors.New("domainGroups must not contain empty group lists: " + domain)
		}
		for _, group := range groups {
			if group == "" {
				return errors.New("domainGroups must not contain empty group names: " + domain)
			}
		}
	}
	for domain, hosts := range opts.DomainHypervisors {
		if len(hosts) == 0 {
			return errors.New("domainHypervisors must not contain empty host lists: " + domain)
		}
	}
	return nil
}

func (opts FilterDomainPinningStepOpts) groupLabel() string {
	if opts.GroupLabel == "" {
		return defaultDomainPinningGroupLabel
	}
	return opts.GroupLabel
}

type FilterDomainPinningStep struct {
	lib.BaseFilter[compute.PlacementRequest, FilterDomainPinningStepOpts]
}

func (s *FilterDomainPinningStep) Init(ctx context.Context, client client.Client, step v1alpha1.FilterSpec) error {
	if err := s.BaseFilter.Init(ctx, client, step); err != nil {
		return err
	}
	if len(s.Options.DomainHypervisors) > 0 {
		logf.FromContext(ctx).Info("WARNING: filter_domain_pinning: domainHypervisors is deprecated, use domainGroups instead")
	}
	return nil
}

// Pin specific domains to dedicated Gardener worker pools (or, deprecated,
// hypervisor hostnames) and keep those hypervisors isolated from all other
// domains.
//
// Failover reservation requests (reserve_for_failover, reuse_failover_reservation)
// carry the owning VM's domain, so a pinned domain's failover slot is confined to
// its dedicated hypervisors and every other domain's slot avoids them.
func (s *FilterDomainPinningStep) Run(traceLog logr.Logger, request compute.PlacementRequest) (*lib.FilterWeigherPipelineStepResult, error) {
	result := s.IncludeAllHostsFromRequest(request)

	// Capacity probes are synthetic requests with no real domain, so they must
	// not be subjected to domain pinning: a probe measures the whole fleet,
	// including pinned hypervisors.
	if request.Intent == api.CapacityProbeIntent {
		return result, nil
	}
	if len(s.Options.DomainGroups) == 0 && len(s.Options.DomainHypervisors) == 0 {
		return result, nil
	}

	// Validate ensures only one of the two options is set. Resolve each host to
	// the key the active option pins on: its worker pool, or (deprecated) its
	// hostname.
	pinning := s.Options.DomainHypervisors
	keyOf := func(host string) string { return host }
	if len(s.Options.DomainGroups) > 0 {
		hostGroups, err := s.hostGroups(result)
		if err != nil {
			traceLog.Error(err, "failed to list hypervisors")
			return nil, err
		}
		pinning = s.Options.DomainGroups
		// Hosts without a known pool map to "", which is never pinned.
		keyOf = func(host string) string { return hostGroups[host] }
	}

	if pinned, ok := pinning[request.DomainName]; ok {
		// Restrict the domain to its pinned hypervisors. Hosts without a known
		// pool are dropped, so the domain fails closed.
		allowed := toSet(pinned)
		for host := range result.Activations {
			if _, ok := allowed[keyOf(host)]; ok {
				continue
			}
			delete(result.Activations, host)
			traceLog.V(1).Info("filtering host not pinned to domain", "host", host, "key", keyOf(host), "domain", request.DomainName)
		}
		return result, nil
	}

	// Any other domain must not land on a hypervisor pinned to some domain.
	reserved := flattenToSet(pinning)
	for host := range result.Activations {
		if _, ok := reserved[keyOf(host)]; !ok {
			continue
		}
		delete(result.Activations, host)
		traceLog.V(1).Info("filtering host reserved for a pinned domain", "host", host, "key", keyOf(host), "domain", request.DomainName)
	}
	return result, nil
}

// hostGroups returns the worker pool of each candidate host that has one.
func (s *FilterDomainPinningStep) hostGroups(result *lib.FilterWeigherPipelineStepResult) (map[string]string, error) {
	hvs := &hv1.HypervisorList{}
	if err := s.Client.List(context.Background(), hvs); err != nil {
		return nil, err
	}
	label := s.Options.groupLabel()
	groups := make(map[string]string)
	for _, hv := range hvs.Items {
		if _, ok := result.Activations[hv.Name]; !ok {
			continue
		}
		if group := hv.Labels[label]; group != "" {
			groups[hv.Name] = group
		}
	}
	return groups, nil
}

func toSet(values []string) map[string]struct{} {
	set := make(map[string]struct{}, len(values))
	for _, v := range values {
		set[v] = struct{}{}
	}
	return set
}

func flattenToSet(m map[string][]string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, values := range m {
		for _, v := range values {
			set[v] = struct{}{}
		}
	}
	return set
}

func init() {
	Index["filter_domain_pinning"] = func() NovaFilter { return &FilterDomainPinningStep{} }
}
