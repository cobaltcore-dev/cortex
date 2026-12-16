// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"github.com/prometheus/client_golang/prometheus"
)

// ReservationControllerMonitor reports per-host overload conditions
// detected by the HostReservationController.
type ReservationControllerMonitor struct {
	oversubscribed *prometheus.GaugeVec
	slotsEvicted   *prometheus.CounterVec
}

func NewReservationControllerMonitor() ReservationControllerMonitor {
	return ReservationControllerMonitor{
		oversubscribed: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "cortex_nova_host_overload",
			Help: "Excess resource units by which a host's VM allocations and reservation blocks exceed its effective capacity. " +
				"Non-zero while the host is overloaded; the oversubscription controller attempts remediation via slot eviction.",
		}, []string{"host", "az", "resource"}),
		slotsEvicted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cortex_committed_resource_host_oversubscribed_evicted_reservations_total",
			Help: "Total number of CR reservation slots evicted by the oversubscription controller. " +
				"A sustained increase indicates recurring oversubscription events in an AZ.",
		}, []string{"az"}),
	}
}

// SetOversubscribed records the excess amount for a host+resource pair.
// Zero clears the violation.
func (m *ReservationControllerMonitor) SetOversubscribed(host, az, resource string, excessUnits float64) {
	if m == nil {
		return
	}
	m.oversubscribed.WithLabelValues(host, az, resource).Set(excessUnits)
}

// ClearHost resets all resource gauges for a host that is no longer over-subscribed.
func (m *ReservationControllerMonitor) ClearHost(host, az string) {
	if m == nil {
		return
	}
	m.oversubscribed.DeletePartialMatch(prometheus.Labels{"host": host, "az": az})
}

// IncSlotsEvicted increments the counter for slots evicted in the given AZ.
func (m *ReservationControllerMonitor) IncSlotsEvicted(az string) {
	if m == nil {
		return
	}
	m.slotsEvicted.WithLabelValues(az).Inc()
}

// Describe implements prometheus.Collector.
func (m *ReservationControllerMonitor) Describe(ch chan<- *prometheus.Desc) {
	m.oversubscribed.Describe(ch)
	m.slotsEvicted.Describe(ch)
}

// Collect implements prometheus.Collector.
func (m *ReservationControllerMonitor) Collect(ch chan<- prometheus.Metric) {
	m.oversubscribed.Collect(ch)
	m.slotsEvicted.Collect(ch)
}
