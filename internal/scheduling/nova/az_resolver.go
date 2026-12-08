// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"sort"

	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AZResolver resolves the hierarchical location (region and availability zone)
// a VM should be placed in, so it no longer has to be inferred from the winning
// host candidate. This lets cortex decide the location up front, even for
// placements that find no host.
type AZResolver interface {
	// Resolve returns the (region, az) for a request. When requestedAZ is set,
	// it is kept as-is and the region is resolved from a hypervisor in that zone.
	// When requestedAZ is empty, an az is picked deterministically from the
	// available zones, seeded by instanceUUID so retries of the same VM land in
	// the same az while different VMs spread evenly across zones.
	Resolve(ctx context.Context, instanceUUID, requestedAZ string) (region, az string, err error)
}

// azResolver is the default AZResolver backed by the hypervisor inventory: the
// set of zones and their region is derived from the topology labels on the
// Hypervisor CRDs.
type azResolver struct{ client.Client }

// NewAZResolver builds the default AZResolver backed by the given client.
func NewAZResolver(c client.Client) AZResolver {
	return &azResolver{Client: c}
}

// Resolve implements AZResolver. It reads the zone/region topology labels from
// the hypervisor inventory and either validates the requested zone or picks one
// deterministically from the available zones.
func (r *azResolver) Resolve(ctx context.Context, instanceUUID, requestedAZ string) (region, az string, err error) {
	hvs := &hv1.HypervisorList{}
	if err := r.List(ctx, hvs); err != nil {
		return "", "", fmt.Errorf("failed to list hypervisors: %w", err)
	}

	// Collect the region of each zone. A zone without a region label cannot be
	// resolved and is skipped; the last region seen for a zone wins, which is
	// stable because a deployment is single-region.
	regionByAZ := make(map[string]string)
	for _, hv := range hvs.Items {
		zone := hv.Labels[corev1.LabelTopologyZone]
		reg := hv.Labels[corev1.LabelTopologyRegion]
		if zone == "" || reg == "" {
			continue
		}
		regionByAZ[zone] = reg
	}

	// A zone requested by Nova is honored as-is; we only need its region.
	if requestedAZ != "" {
		reg, ok := regionByAZ[requestedAZ]
		if !ok {
			return "", "", fmt.Errorf("no hypervisor with a region label found for requested availability zone %q", requestedAZ)
		}
		return reg, requestedAZ, nil
	}

	if len(regionByAZ) == 0 {
		return "", "", errNoAvailabilityZones
	}

	// Pick deterministically, seeded by the instance UUID: the sorted zone list
	// gives a stable ordering, and the UUID hash selects an index into it. The
	// same VM therefore always resolves to the same zone (retries are stable),
	// while distinct UUIDs distribute evenly across the zones.
	azs := make([]string, 0, len(regionByAZ))
	for zone := range regionByAZ {
		azs = append(azs, zone)
	}
	sort.Strings(azs)
	h := fnv.New32a()
	// fnv.Write never returns an error.
	_, _ = h.Write([]byte(instanceUUID))
	picked := azs[h.Sum32()%uint32(len(azs))] //nolint:gosec // index is bounded by len(azs)
	return regionByAZ[picked], picked, nil
}

// errNoAvailabilityZones is returned when no zone can be resolved from the
// hypervisor inventory.
var errNoAvailabilityZones = errors.New("no availability zones found in hypervisor inventory")
