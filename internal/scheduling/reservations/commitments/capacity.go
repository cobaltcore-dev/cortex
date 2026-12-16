// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"
	"errors"
	"fmt"

	"github.com/sapcc/go-api-declarations/liquid"
	. "go.xyrillian.de/gg/option"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	knowledge "github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
)

// ErrCapacityNotReady is returned by CalculateCapacity when one or more FlavorGroupCapacity
// CRDs have Ready=False, indicating the controller's last probe cycle failed. Callers should
// return 503 Service Unavailable rather than serving potentially stale data.
var ErrCapacityNotReady = errors.New("one or more FlavorGroupCapacity CRDs are not ready")

// quantityValue returns the int64 value stored under key in a CRD resource map, or 0 if absent.
func quantityValue(m map[string]resource.Quantity, key string) int64 {
	if qty, ok := m[key]; ok {
		return qty.Value()
	}
	return 0
}

// CapacityCalculator computes capacity reports for Limes LIQUID API.
type CapacityCalculator struct {
	client client.Client
	conf   APIConfig
}

func NewCapacityCalculator(client client.Client, conf APIConfig) *CapacityCalculator {
	return &CapacityCalculator{client: client, conf: conf}
}

// CalculateCapacity computes per-AZ capacity for all flavor groups from the disjoint attribution
// (Status.Attributed) the capacity controller pre-computes: reported = occupied (running +
// committed-unused) + contested free, with failover already excluded. For each group three
// resources are reported — _instances/_ram/_cores — rendered per group type: fixed-ratio groups
// report in smallest-flavor slots, variable-ratio groups report raw memory/cores. Usage is always
// None (Limes derives it from the separate Report-Usage endpoint). See
// docs/03-reservations-and-inventory/07-capacity-reporting.md.
func (c *CapacityCalculator) CalculateCapacity(ctx context.Context, req liquid.ServiceCapacityRequest) (liquid.ServiceCapacityReport, error) {
	flavorGroups, err := knowledge.GetAllFlavorGroups(ctx, c.client, nil)
	if err != nil {
		return liquid.ServiceCapacityReport{}, fmt.Errorf("failed to get flavor groups: %w", err)
	}

	var infoVersion int64 = -1
	if knowledgeCRD, err := knowledge.GetFlavorGroupsKnowledge(ctx, c.client); err == nil && knowledgeCRD != nil && !knowledgeCRD.Status.LastContentChange.IsZero() {
		infoVersion = knowledgeCRD.Status.LastContentChange.Unix()
	}

	var capacityList v1alpha1.FlavorGroupCapacityList
	if err := c.client.List(ctx, &capacityList); err != nil {
		return liquid.ServiceCapacityReport{}, fmt.Errorf("failed to list FlavorGroupCapacity CRDs: %w", err)
	}
	type groupAZKey struct{ group, az string }
	crdByKey := make(map[groupAZKey]*v1alpha1.FlavorGroupCapacity, len(capacityList.Items))
	for i := range capacityList.Items {
		crd := &capacityList.Items[i]
		crdByKey[groupAZKey{crd.Spec.FlavorGroup, crd.Spec.AvailabilityZone}] = crd
	}

	report := liquid.ServiceCapacityReport{
		InfoVersion: infoVersion,
		Resources:   make(map[liquid.ResourceName]*liquid.ResourceCapacityReport),
	}

	for groupName, groupData := range flavorGroups {
		resCfg := c.conf.ResourceConfigForGroup(groupName)
		// Skip groups not configured for capacity reporting.
		if !resCfg.RAM.HasCapacity && !resCfg.Cores.HasCapacity && !resCfg.Instances.HasCapacity {
			continue
		}

		ramUnitBytes := int64(resCfg.RAM.RAMUnitMiB()) * 1024 * 1024 //nolint:gosec
		memKey := string(v1alpha1.CommittedResourceTypeMemory)
		coresKey := string(v1alpha1.CommittedResourceTypeCores)

		ramAZCapacity := make(map[liquid.AvailabilityZone]*liquid.AZResourceCapacityReport, len(req.AllAZs))
		coresAZCapacity := make(map[liquid.AvailabilityZone]*liquid.AZResourceCapacityReport, len(req.AllAZs))
		instancesAZCapacity := make(map[liquid.AvailabilityZone]*liquid.AZResourceCapacityReport, len(req.AllAZs))

		for _, az := range req.AllAZs {
			crd, ok := crdByKey[groupAZKey{groupName, string(az)}]
			if !ok {
				ramAZCapacity[az] = &liquid.AZResourceCapacityReport{Capacity: 0}
				coresAZCapacity[az] = &liquid.AZResourceCapacityReport{Capacity: 0}
				instancesAZCapacity[az] = &liquid.AZResourceCapacityReport{Capacity: 0}
				continue
			}

			if !apimeta.IsStatusConditionTrue(crd.Status.Conditions, v1alpha1.FlavorGroupCapacityConditionReady) {
				return liquid.ServiceCapacityReport{}, fmt.Errorf("%w: flavorGroup=%s az=%s", ErrCapacityNotReady, groupName, string(az))
			}

			// Render from the disjoint attribution the capacity controller computed: reported =
			// occupied (running + committed-unused) + contested free, with failover already excluded.
			// Fixed-ratio groups report in smallest-flavor slots (1 ram unit == 1 slot, cores =
			// slots × cores-per-slot); variable-ratio groups report raw memory/cores — never
			// slots × smallest-flavor, which would undercount the non-binding dimension.
			var slots uint64
			var rawMem, rawCores int64
			if crd.Status.Attributed != nil {
				slots = uint64(max(crd.Status.Attributed.Slots, 0)) //nolint:gosec // slot count is non-negative
				rawMem = quantityValue(crd.Status.Attributed.Resources, memKey)
				rawCores = quantityValue(crd.Status.Attributed.Resources, coresKey)
			}

			instancesCapacity := slots
			var ramCapacity, coresCapacity uint64
			if groupData.HasFixedRamCoreRatio() {
				ramCapacity = slots
				coresCapacity = slots * groupData.SmallestFlavor.VCPUs
			} else {
				if ramUnitBytes > 0 {
					ramCapacity = uint64(rawMem) / uint64(ramUnitBytes) //nolint:gosec // raw bytes non-negative
				}
				coresCapacity = uint64(rawCores) //nolint:gosec // raw cores non-negative
			}

			// Usage is intentionally None: Limes derives project usage from the separate
			// Report-Usage endpoint, so a usage value here is unused and would only invite
			// misinterpretation of reserved-vs-free capacity.
			ramAZCapacity[az] = &liquid.AZResourceCapacityReport{Capacity: ramCapacity, Usage: None[uint64]()}
			coresAZCapacity[az] = &liquid.AZResourceCapacityReport{Capacity: coresCapacity, Usage: None[uint64]()}
			instancesAZCapacity[az] = &liquid.AZResourceCapacityReport{Capacity: instancesCapacity, Usage: None[uint64]()}
		}

		if resCfg.RAM.HasCapacity {
			report.Resources[liquid.ResourceName(ResourceNameRAM(groupName))] = &liquid.ResourceCapacityReport{
				PerAZ: ramAZCapacity,
			}
		}
		if resCfg.Cores.HasCapacity {
			report.Resources[liquid.ResourceName(ResourceNameCores(groupName))] = &liquid.ResourceCapacityReport{
				PerAZ: coresAZCapacity,
			}
		}
		if resCfg.Instances.HasCapacity {
			report.Resources[liquid.ResourceName(ResourceNameInstances(groupName))] = &liquid.ResourceCapacityReport{
				PerAZ: instancesAZCapacity,
			}
		}
	}

	return report, nil
}
