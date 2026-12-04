// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"
	"time"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/prometheus/client_golang/prometheus"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var allocationRatioMonitorLog = ctrl.Log.WithName("allocation-ratio-monitor").WithValues("module", "committed-resources")

// AllocationRatioMonitor reports the fraction of committed memory that is
// currently allocated, aggregated by availability zone and flavor group.
//
// The metric is emitted at scrape time by listing all CommittedResource CRDs.
// It aggregates by summing the numerator and denominator separately across CRs
// in the same (az, flavor_group) bucket before dividing, to avoid distortion
// from differently-sized commitments.
//
// CRs whose Billing or Scheduling status has not yet been populated are excluded
// from the respective perspective bucket entirely — they neither inflate the
// denominator nor contribute a zero to the numerator.
type AllocationRatioMonitor struct {
	client client.Client
	desc   *prometheus.Desc
}

// NewAllocationRatioMonitor creates a new AllocationRatioMonitor.
func NewAllocationRatioMonitor(c client.Client) AllocationRatioMonitor {
	return AllocationRatioMonitor{
		client: c,
		desc: prometheus.NewDesc(
			"cortex_committed_resource_allocation_ratio",
			"Fraction of committed memory currently allocated, aggregated by availability zone and flavor group.",
			[]string{"az", "flavor_group", "perspective"},
			nil,
		),
	}
}

// Describe implements prometheus.Collector.
func (m *AllocationRatioMonitor) Describe(ch chan<- *prometheus.Desc) {
	ch <- m.desc
}

// Collect implements prometheus.Collector. Lists all CommittedResource CRDs and
// emits the allocation ratio per (az, flavor_group, perspective) group.
func (m *AllocationRatioMonitor) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var list v1alpha1.CommittedResourceList
	if err := m.client.List(ctx, &list); err != nil {
		allocationRatioMonitorLog.Error(err, "failed to list CommittedResources")
		return
	}

	type key struct{ az, flavorGroup string }
	type sums struct {
		billingSpecSum    int64
		billingUsedSum    int64
		schedulingSpecSum int64
		schedulingUsedSum int64
	}
	buckets := make(map[key]*sums)

	for _, cr := range list.Items {
		// Only memory CRs have a scheduling perspective (cores CRs use an arithmetic check only).
		if cr.Spec.ResourceType != v1alpha1.CommittedResourceTypeMemory {
			continue
		}
		// Skip zero-amount CRs to avoid division by zero in the per-CR ratio.
		if cr.Spec.Amount.Value() == 0 {
			continue
		}
		// Skip inactive CRs — only confirmed and guaranteed CRs have placed Reservation slots.
		if !cr.IsActive() {
			continue
		}

		k := key{az: cr.Spec.AvailabilityZone, flavorGroup: cr.Spec.FlavorGroupName}
		b := buckets[k]
		if b == nil {
			b = &sums{}
			buckets[k] = b
		}
		specAmount := cr.Spec.Amount.Value()

		// Billing perspective: skip CRs that have not yet been reconciled by the
		// UsageReconciler to avoid distorting the aggregate with unreconciled zeros.
		if cr.Status.Billing != nil {
			billingUsed := int64(0)
			if used, ok := cr.Status.Billing.UsedResources["memory"]; ok {
				billingUsed = used.Value()
			}
			b.billingSpecSum += specAmount
			b.billingUsedSum += billingUsed
		}

		// Scheduling perspective: skip CRs whose scheduling status has not been
		// written yet, for the same reason.
		if cr.Status.Scheduling != nil {
			schedulingUsed := int64(0)
			if used, ok := cr.Status.Scheduling.UsedResources["memory"]; ok {
				schedulingUsed = used.Value()
			}
			b.schedulingSpecSum += specAmount
			b.schedulingUsedSum += schedulingUsed
		}
	}

	for k, b := range buckets {
		if b.billingSpecSum > 0 {
			ch <- prometheus.MustNewConstMetric(
				m.desc,
				prometheus.GaugeValue,
				float64(b.billingUsedSum)/float64(b.billingSpecSum),
				k.az, k.flavorGroup, "billing",
			)
		}
		if b.schedulingSpecSum > 0 {
			ch <- prometheus.MustNewConstMetric(
				m.desc,
				prometheus.GaugeValue,
				float64(b.schedulingUsedSum)/float64(b.schedulingSpecSum),
				k.az, k.flavorGroup, "scheduling",
			)
		}
	}
}
