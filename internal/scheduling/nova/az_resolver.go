// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"sort"

	api "github.com/cobaltcore-dev/cortex/api/external/nova"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/compute"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	vmv1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AZResolver decides the hierarchical location (region and availability zone) a
// VM should be placed in and writes it onto the request, so it no longer has to
// be inferred from the winning host candidate. This lets cortex settle the
// location up front — even for a placement that finds no host.
type AZResolver interface {
	// Resolve fills req.Region and req.AvailabilityZone in place. It is a no-op
	// for requests cortex does not own a VM for (non-KVM family, or an intent
	// Nova does not drive). Otherwise it resolves the location in precedence
	// order:
	//   1. If a VirtualMachine already exists for req.InstanceUUID, its immutable
	//      region/az are reused, so retries and later intents (migration,
	//      resize, evacuate) stay in the VM's original zone.
	//   2. Else if req.AvailabilityZone is set, it is kept and its region
	//      resolved from the hypervisor inventory.
	//   3. Else an az is picked deterministically from the available zones,
	//      seeded by req.InstanceUUID, so different VMs spread evenly across them.
	Resolve(ctx context.Context, req *compute.PlacementRequest) error
}

// azResolver is the default AZResolver backed by the hypervisor inventory: the
// set of zones and their region is derived from the topology labels on the
// Hypervisor CRDs.
type azResolver struct{ client.Client }

// NewAZResolver builds the default AZResolver backed by the given client.
func NewAZResolver(c client.Client) AZResolver {
	return &azResolver{Client: c}
}

// Resolve implements AZResolver.
func (r *azResolver) Resolve(ctx context.Context, req *compute.PlacementRequest) error {
	// Only resolve where cortex owns the VM: KVM placements driven by a Nova
	// intent. Everything else keeps whatever location the request already has.
	if req.HypervisorFamily != api.HypervisorFamilyKVM || !slices.Contains(api.NovaIntents, req.Intent) {
		return nil
	}
	region, az, err := r.resolve(ctx, req.InstanceUUID, req.AvailabilityZone)
	if err != nil {
		return err
	}
	req.Region, req.AvailabilityZone = region, az
	return nil
}

// resolve computes the (region, az) for an instance following the precedence
// documented on AZResolver.Resolve.
func (r *azResolver) resolve(ctx context.Context, instanceUUID, requestedAZ string) (region, az string, err error) {
	// An already-placed VM's region/az are immutable on the CRD; reuse them.
	if instanceUUID != "" {
		existing := &vmv1alpha1.VirtualMachine{}
		switch err := r.Get(ctx, client.ObjectKey{Name: instanceUUID}, existing); {
		case err == nil:
			if existing.Spec.Region != "" && existing.Spec.AZ != "" {
				return existing.Spec.Region, existing.Spec.AZ, nil
			}
		case apierrors.IsNotFound(err):
			// Not placed yet: resolve a fresh location below.
		default:
			return "", "", fmt.Errorf("failed to get virtual machine %q: %w", instanceUUID, err)
		}
	}

	hvs := &hv1.HypervisorList{}
	if err := r.List(ctx, hvs); err != nil {
		return "", "", fmt.Errorf("failed to list hypervisors: %w", err)
	}

	// Map each zone to its region from the topology labels. Zones without a
	// region label are skipped.
	regionByAZ := make(map[string]string)
	for _, hv := range hvs.Items {
		zone := hv.Labels[corev1.LabelTopologyZone]
		reg := hv.Labels[corev1.LabelTopologyRegion]
		if zone == "" || reg == "" {
			continue
		}
		regionByAZ[zone] = reg
	}

	// A requested zone is honored as-is; we only resolve its region.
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

	// Index a sorted zone list by the UUID hash — stable per VM,
	// uniform across VMs.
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
