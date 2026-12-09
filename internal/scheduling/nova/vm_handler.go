// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	api "github.com/cobaltcore-dev/cortex/api/external/nova"
	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/lib"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	vmv1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// VirtualMachineHandler maps a processed scheduling decision into a
// vm-operator VirtualMachine resource and upserts it. The VirtualMachine is
// routed to the cluster matching its availability zone by the multicluster
// client's VirtualMachineRouter.
type VirtualMachineHandler struct {
	client.Client
}

// errNoValidHost is recorded on the VM's cortex spec when the pipeline ran but
// no host survived it.
var errNoValidHost = errors.New("no valid host found")

// describeOutcome derives the scheduling error and explanation recorded on the
// VM's cortex spec. The explanation is only available if the pipeline ran.
func describeOutcome(result compute.PlacementResult, schedErr error) (schedulingError, explanation string) {
	switch {
	case schedErr != nil:
		return schedErr.Error(), ""
	case result.TargetHost == nil:
		return errNoValidHost.Error(), lib.GenerateExplanation(&result, nil)
	default:
		return "", lib.GenerateExplanation(&result, nil)
	}
}

// Upsert creates or patches the VirtualMachine resource described by the
// scheduling outcome and request. Region and AZ are read from schedReq (resolved
// up front); they are immutable on the CRD and only written on create. Mutable
// fields (cortex spec, labels) are patched on updates. A human-readable
// explanation of the result and the intent are recorded on the VM's cortex spec.
// Failed schedulings are recorded as well: schedErr is set when the pipeline
// could not run, and an empty result means no host survived the pipeline. In
// both cases the scheduling error is written to the cortex spec, so failed
// placements can be debugged from the VM resource.
// Conditions are owned by the vm-operator and never written here.
func (h *VirtualMachineHandler) Upsert(ctx context.Context, result compute.PlacementResult, schedErr error, request api.ExternalSchedulerRequest, schedReq compute.PlacementRequest, intent v1alpha1.SchedulingIntent) error {
	log := ctrl.LoggerFrom(ctx)

	region, az := schedReq.Region, schedReq.AvailabilityZone
	if region == "" || az == "" {
		return fmt.Errorf("missing region or availability zone for virtual machine %q: region=%q az=%q", request.Spec.Data.InstanceUUID, region, az)
	}

	schedulingError, explanation := describeOutcome(result, schedErr)
	targetHost := ""
	if result.TargetHost != nil {
		targetHost = *result.TargetHost
	}

	// Start building up the virtual machine resource with metadata.
	vm := &vmv1alpha1.VirtualMachine{}
	vm.ObjectMeta = metav1.ObjectMeta{
		Name: request.Spec.Data.InstanceUUID,
		Labels: map[string]string{
			vmv1alpha1.LabelRegion: region,
			vmv1alpha1.LabelAZ:     az,
		},
	}

	// Add hierarchical location information to the virtual machine spec.
	vm.Spec.Region = region
	vm.Spec.AZ = az

	// Derive the hypervisor type from the flavor extra spec hypervisor type.
	if hvType, ok := request.Spec.Data.Flavor.
		Data.ExtraSpecs["capabilities:hypervisor_type"]; ok {
		switch {
		case strings.EqualFold(hvType, "CH"):
			vm.Spec.HypervisorType = new(vmv1alpha1.HypervisorTypeCH)
		case strings.EqualFold(hvType, "QEMU"):
			vm.Spec.HypervisorType = new(vmv1alpha1.HypervisorTypeQEMU)
		default:
			return fmt.Errorf("unsupported hypervisor type %q", hvType)
		}
	} else {
		return errors.New("hypervisor type not specified in flavor extra specs")
	}

	// Derive the hypervisor resources from the flavor size.
	flavor := request.Spec.Data.Flavor.Data
	vm.Spec.Resources = map[vmv1alpha1.ResourceName]resource.Quantity{
		vmv1alpha1.ResourceCPU:    *resource.NewQuantity(int64(flavor.VCPUs), resource.DecimalSI),             //nolint:gosec
		vmv1alpha1.ResourceMemory: *resource.NewQuantity(int64(flavor.MemoryMB)*1024*1024, resource.BinarySI), //nolint:gosec
	}

	// Build the nova information from the request data
	vm.Spec.Nova.Ownership = vmv1alpha1.Ownership{
		Project: request.Spec.Data.ProjectID,
		User:    request.Spec.Data.UserID,
	}
	vm.Spec.Nova.Flavor = vmv1alpha1.Flavor{
		Name:       request.Spec.Data.Flavor.Data.Name,
		FlavorID:   request.Spec.Data.Flavor.Data.FlavorID,
		ExtraSpecs: request.Spec.Data.Flavor.Data.ExtraSpecs,
	}
	props := make(map[string]string) // Needs conversion from map[string]any
	for k, v := range request.Spec.Data.Image.Data.Properties.Data {
		if vStr, ok := v.(string); ok {
			props[k] = vStr
		} else {
			log.V(1).Info("skipping non-string image property",
				"key", k, "value", v)
		}
	}
	vm.Spec.Nova.Image = vmv1alpha1.Image{
		UUID:       request.Spec.Data.Image.Data.ID,
		Properties: props,
	}
	if request.Spec.Data.InstanceGroup != nil {
		group := request.Spec.Data.InstanceGroup.Data
		vm.Spec.Nova.InstanceGroup = &vmv1alpha1.InstanceGroup{
			UUID:   group.UUID,
			Policy: group.Policy,
		}
	}

	// Write the cortex spec (our scheduling result). The intent was resolved by
	// the API layer (with a graceful fallback to CreateIntent for initial
	// placements) and passed in. SchedulingError is empty on success.
	vm.Spec.Cortex = &vmv1alpha1.CortexSpec{SchedulingError: schedulingError}
	for _, host := range result.OrderedHosts {
		vm.Spec.Cortex.SchedulingCandidates = append(vm.Spec.Cortex.SchedulingCandidates, vmv1alpha1.HostRef{
			APIVersion: hv1.GroupVersion.String(),
			Kind:       "Hypervisor",
			Name:       host,
		})
	}
	vm.Spec.Cortex.SchedulingExplanation = explanation
	vm.Spec.Cortex.SchedulingIntent = string(intent)

	// If the vm resource doesn't exist yet, create it.
	vmInCluster := &vmv1alpha1.VirtualMachine{}
	err := h.Get(ctx, types.NamespacedName{
		Namespace: vm.Namespace,
		Name:      vm.Name,
	}, vmInCluster)
	if err != nil && apierrors.IsNotFound(err) {
		// First time we see this VM: this intent is its first transition. We
		// cannot report a scheduled generation yet (nothing is persisted), so we
		// leave ScheduledGeneration unset. Conditions are owned by the vm-operator
		// and never written here, so the status subresource is left untouched.
		vm.Spec.Cortex.SchedulingTime = new(metav1.Now())
		if err := h.Create(ctx, vm); err != nil {
			return fmt.Errorf("failed to create VM: %w", err)
		}
		log.Info("created virtual machine resource", "instanceUUID", vm.Name, "targetHost", targetHost, "intent", intent, "schedulingError", schedulingError)
		return nil
	} else if err != nil {
		return fmt.Errorf("error talking to apiserver: %w", err)
	}

	// The vm already exists, so update the existing resource with the new
	// object meta and spec. For map data like the labels, we preserve
	// existing map entries that are not inside the new object, and only
	// store/override the entries that are present in the new object.
	// In contrast, for the scheduling candidates we completely replace the
	// existing list with the new list from the object. For the remaining spec
	// fields, we follow the same approach as for labels: preserve existing
	// entries that are not present in the new object, and only store/override
	// the entries that are present in the new object.
	if vmInCluster.Labels == nil {
		vmInCluster.Labels = map[string]string{}
	}
	maps.Copy(vmInCluster.Labels, vm.Labels)
	// Region and AZ are immutable and are only ever written on create, so we
	// leave vmInCluster.Spec.Region and vmInCluster.Spec.AZ untouched.
	vmInCluster.Spec.HypervisorType = vm.Spec.HypervisorType
	if vmInCluster.Spec.Resources == nil {
		vmInCluster.Spec.Resources = map[vmv1alpha1.ResourceName]resource.Quantity{}
	}
	maps.Copy(vmInCluster.Spec.Resources, vm.Spec.Resources)
	// Nova does not expose the project's domain; it is populated out of band
	// (via keystone) and must not be clobbered by a scheduling write.
	domain := vmInCluster.Spec.Nova.Ownership.Domain
	vmInCluster.Spec.Nova = vm.Spec.Nova
	vmInCluster.Spec.Nova.Ownership.Domain = domain
	if vmInCluster.Spec.Cortex == nil {
		vmInCluster.Spec.Cortex = &vmv1alpha1.CortexSpec{}
	}
	vmInCluster.Spec.Cortex.SchedulingCandidates = vm.Spec.Cortex.SchedulingCandidates
	vmInCluster.Spec.Cortex.SchedulingExplanation = vm.Spec.Cortex.SchedulingExplanation
	// Overwrite any error left from a previous attempt (cleared on success).
	vmInCluster.Spec.Cortex.SchedulingError = vm.Spec.Cortex.SchedulingError
	// SchedulingTime marks a change of intent; only bump it when the intent
	// actually transitioned, otherwise carry the existing timestamp forward.
	if vmInCluster.Spec.Cortex.SchedulingIntent != vm.Spec.Cortex.SchedulingIntent {
		vmInCluster.Spec.Cortex.SchedulingTime = new(metav1.Now())
	}
	vmInCluster.Spec.Cortex.SchedulingIntent = vm.Spec.Cortex.SchedulingIntent
	// Record the generation we observed on the resource we just read.
	vmInCluster.Spec.Cortex.ScheduledGeneration = vmInCluster.Generation
	if err := h.Update(ctx, vmInCluster); err != nil {
		return fmt.Errorf("failed to update VM: %w", err)
	}
	log.Info("updated virtual machine resource", "instanceUUID", vm.Name, "targetHost", targetHost, "intent", intent, "schedulingError", schedulingError)
	return nil
}
