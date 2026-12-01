// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package weighers

import (
	"context"

	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	"github.com/go-logr/logr"

	api "github.com/cobaltcore-dev/cortex/api/external/nova"
	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/lib"
)

// Options for the KVM committed resource reservation weigher.
type KVMCommittedResourceReservationOpts struct {
	// Weight assigned to hosts that have a matching Reservation with free capacity.
	// Activations are tanh-squashed before being summed into the pipeline, so values
	// beyond ~3.0 saturate (tanh(3)≈0.995) and have no additional effect on their own;
	// the pipeline-level multiplier is the lever for making this weigher dominate.
	// Default: 3.0
	ReservationHostWeight *float64 `json:"reservationHostWeight,omitempty"`
	// Weight assigned to hosts without a matching Reservation. Default 0.0 means such
	// hosts receive no boost from this weigher, maximising the gap to reservation hosts.
	// Default: 0.0
	DefaultHostWeight *float64 `json:"defaultHostWeight,omitempty"`
}

func (o KVMCommittedResourceReservationOpts) Validate() error {
	return nil
}

func (o KVMCommittedResourceReservationOpts) GetReservationHostWeight() float64 {
	if o.ReservationHostWeight == nil {
		return 3.0
	}
	return *o.ReservationHostWeight
}

func (o KVMCommittedResourceReservationOpts) GetDefaultHostWeight() float64 {
	if o.DefaultHostWeight == nil {
		return 0.0
	}
	return *o.DefaultHostWeight
}

// KVMCommittedResourceReservationStep weighs hosts based on committed resource reservations.
// Hosts that have a ready Reservation matching the request's project and flavor group,
// with enough free memory capacity for the requested VM, receive a higher weight.
type KVMCommittedResourceReservationStep struct {
	lib.BaseWeigher[compute.PlacementRequest, KVMCommittedResourceReservationOpts]
}

// Run the weigher step.
// Hosts with a matching CommittedResourceReservation (project + flavor group + free capacity) get a higher weight.
func (s *KVMCommittedResourceReservationStep) Run(traceLog logr.Logger, request compute.PlacementRequest) (*lib.FilterWeigherPipelineStepResult, error) {
	result := s.IncludeAllHostsFromRequest(request)

	// Skip for failover reservation scheduling — CR reservations should not influence
	// where failover capacity is placed.
	if request.Intent == api.ReserveForFailoverIntent {
		traceLog.V(1).Info("skipping committed resource reservation weigher for failover reservation intent")
		return result, nil
	}

	projectID := request.ProjectID
	az := request.AvailabilityZone
	resourceGroup := request.ResourceGroup
	if resourceGroup == "" {
		traceLog.V(1).Info("skipping committed resource reservation weigher: no resource group in request")
		return result, nil
	}

	// Flavor memory in bytes for free-capacity check (already bytes, per-instance).
	reqMem := request.InstanceCapacity[hv1.ResourceMemory]
	flavorMemoryBytes := reqMem.Value()

	var reservations v1alpha1.ReservationList
	if err := s.Client.List(context.Background(), &reservations); err != nil {
		return nil, err
	}

	// Collect hosts that have a matching reservation with sufficient free capacity.
	reservationHosts := make(map[string]bool)
	for i := range reservations.Items {
		res := &reservations.Items[i]
		if !res.IsReady() {
			continue
		}
		if res.Spec.Type != v1alpha1.ReservationTypeCommittedResource {
			continue
		}
		cr := res.Spec.CommittedResourceReservation
		if cr == nil {
			continue
		}
		if cr.ProjectID != projectID {
			continue
		}
		if cr.ResourceGroup != resourceGroup {
			continue
		}
		if res.Spec.AvailabilityZone != az {
			continue
		}
		if freeMemoryBytes(res) >= flavorMemoryBytes {
			reservationHosts[res.Status.Host] = true
			traceLog.V(1).Info("found committed resource reservation with free capacity",
				"reservation", res.Name,
				"host", res.Status.Host,
				"project", projectID,
				"resourceGroup", resourceGroup,
			)
		}
	}

	reservationWeight := s.Options.GetReservationHostWeight()
	defaultWeight := s.Options.GetDefaultHostWeight()

	for _, host := range request.Hosts {
		if reservationHosts[host.ComputeHost] {
			result.Activations[host.ComputeHost] = reservationWeight
		} else {
			result.Activations[host.ComputeHost] = defaultWeight
		}
	}

	return result, nil
}

// freeMemoryBytes returns the free memory in bytes for a committed resource reservation.
func freeMemoryBytes(res *v1alpha1.Reservation) int64 {
	totalMemQ := res.Spec.Resources[hv1.ResourceMemory]
	total := totalMemQ.Value()
	if res.Status.CommittedResourceReservation == nil {
		return total
	}
	var confirmed int64
	for _, alloc := range res.Status.CommittedResourceReservation.Allocation {
		if used, ok := alloc.Resources[hv1.ResourceMemory]; ok {
			confirmed += used.Value()
		}
	}
	remaining := total - confirmed
	if remaining < 0 {
		return 0
	}
	return remaining
}

func init() {
	Index["kvm_committed_resource_reservation"] = func() NovaWeigher {
		return &KVMCommittedResourceReservationStep{}
	}
}
