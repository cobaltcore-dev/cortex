// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"errors"
	"testing"
	"time"

	api "github.com/cobaltcore-dev/cortex/api/external/nova"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/compute"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	vmopv1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func vmTestScheme(t *testing.T) *runtime.Scheme {
	scheme := runtime.NewScheme()
	if err := hv1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme hv1: %v", err)
	}
	if err := vmopv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme vmop: %v", err)
	}
	return scheme
}

// vmTestRequest builds a minimal scheduling request targeting compute-1 /
// hv-host-1 with a 4 vCPU, 8 GiB flavor.
func vmTestRequest() api.ExternalSchedulerRequest {
	req := api.ExternalSchedulerRequest{
		Hosts: []api.ExternalSchedulerHost{
			{ComputeHost: "compute-1", HypervisorHostname: "hv-host-1"},
		},
	}
	req.Spec.Data.InstanceUUID = "vm-uuid-1"
	req.Spec.Data.ProjectID = "project-1"
	req.Spec.Data.UserID = "user-1"
	req.Spec.Data.AvailabilityZone = "az-1"
	req.Spec.Data.SchedulerHints = map[string]any{"_nova_check_type": "create"}
	req.Spec.Data.Flavor.Data = api.NovaFlavor{
		Name:     "m1.large",
		FlavorID: "f1",
		VCPUs:    4,
		MemoryMB: 8192,
		ExtraSpecs: map[string]string{
			"capabilities:hypervisor_type": "QEMU",
		},
	}
	req.Spec.Data.Image.Data = api.NovaImageMeta{ID: "image-1"}
	return req
}

func vmTestResult(targetHost *string) compute.PlacementResult {
	res := compute.PlacementResult{TargetHost: targetHost}
	if targetHost != nil {
		res.OrderedHosts = []string{*targetHost}
	}
	return res
}

func vmTestHypervisor(region string) *hv1.Hypervisor {
	labels := map[string]string{corev1.LabelTopologyZone: "az-1"}
	if region != "" {
		labels[corev1.LabelTopologyRegion] = region
	}
	return &hv1.Hypervisor{ObjectMeta: metav1.ObjectMeta{Name: "compute-1", Labels: labels}}
}

func TestVirtualMachineHandlerCreate(t *testing.T) {
	scheme := vmTestScheme(t)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&vmopv1alpha1.VirtualMachine{}).
		WithObjects(vmTestHypervisor("region-1")).
		Build()
	h := &VirtualMachineHandler{Client: fakeClient}

	targetHost := "compute-1"
	if err := h.Upsert(context.Background(), vmTestResult(&targetHost), nil, vmTestRequest(), compute.PlacementRequest{Region: "region-1", AvailabilityZone: "az-1"}, api.CreateIntent); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	vm := &vmopv1alpha1.VirtualMachine{}
	if err := fakeClient.Get(context.Background(), client.ObjectKey{Name: "vm-uuid-1"}, vm); err != nil {
		t.Fatalf("get created vm: %v", err)
	}
	if vm.Spec.Region != "region-1" || vm.Spec.AZ != "az-1" {
		t.Errorf("region/az = %q/%q, want region-1/az-1", vm.Spec.Region, vm.Spec.AZ)
	}
	if len(vm.Spec.Cortex.SchedulingCandidates) != 1 || vm.Spec.Cortex.SchedulingCandidates[0].Name != "compute-1" {
		t.Errorf("scheduling candidates = %+v, want name compute-1", vm.Spec.Cortex.SchedulingCandidates)
	}
	if cpu := vm.Spec.Resources[vmopv1alpha1.ResourceCPU]; cpu.Value() != 4 {
		t.Errorf("cpu = %d, want 4", cpu.Value())
	}
	if mem := vm.Spec.Resources[vmopv1alpha1.ResourceMemory]; mem.Value() != 8192*1024*1024 {
		t.Errorf("memory = %d, want %d", mem.Value(), 8192*1024*1024)
	}
	if vm.Spec.Nova.Ownership.Project != "project-1" || vm.Spec.Nova.Flavor.Name != "m1.large" {
		t.Errorf("nova spec = %+v, want project-1 / m1.large", vm.Spec.Nova)
	}
	// Intent is the VM's first transition, so a timestamp is stamped, but no
	// generation has been scheduled yet.
	if vm.Spec.Cortex.SchedulingIntent != string(api.CreateIntent) {
		t.Errorf("intent = %q, want %q", vm.Spec.Cortex.SchedulingIntent, api.CreateIntent)
	}
	if vm.Spec.Cortex.SchedulingTime == nil {
		t.Error("expected SchedulingTime to be stamped on create")
	}
	if vm.Spec.Cortex.ScheduledGeneration != 0 {
		t.Errorf("scheduledGeneration = %d, want 0 on create", vm.Spec.Cortex.ScheduledGeneration)
	}
	// A successful scheduling records no error.
	if vm.Spec.Cortex.SchedulingError != "" {
		t.Errorf("schedulingError = %q, want empty on success", vm.Spec.Cortex.SchedulingError)
	}
	// Conditions are owned by the vm-operator and must not be written here.
	if len(vm.Status.Conditions) != 0 {
		t.Errorf("expected no conditions written, got %+v", vm.Status.Conditions)
	}
}

func TestVirtualMachineHandlerUpdate(t *testing.T) {
	scheme := vmTestScheme(t)
	existing := &vmopv1alpha1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name: "vm-uuid-1",
		},
		Spec: vmopv1alpha1.VMSpec{
			Region: "region-1",
			AZ:     "az-1",
			Nova: vmopv1alpha1.NovaSpec{
				// Domain is populated out of band (keystone) and must survive a
				// scheduling update.
				Ownership: vmopv1alpha1.Ownership{Domain: "domain-1"},
			},
			Cortex: &vmopv1alpha1.CortexSpec{SchedulingIntent: string(api.CreateIntent)},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&vmopv1alpha1.VirtualMachine{}).
		WithObjects(vmTestHypervisor("region-1"), existing).
		Build()
	h := &VirtualMachineHandler{Client: fakeClient}

	targetHost := "compute-1"
	if err := h.Upsert(context.Background(), vmTestResult(&targetHost), nil, vmTestRequest(), compute.PlacementRequest{Region: "region-1", AvailabilityZone: "az-1"}, api.CreateIntent); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	vm := &vmopv1alpha1.VirtualMachine{}
	if err := fakeClient.Get(context.Background(), client.ObjectKey{Name: "vm-uuid-1"}, vm); err != nil {
		t.Fatalf("get vm: %v", err)
	}
	if len(vm.Spec.Cortex.SchedulingCandidates) != 1 || vm.Spec.Cortex.SchedulingCandidates[0].Name != "compute-1" {
		t.Errorf("scheduling candidates = %+v, want name compute-1", vm.Spec.Cortex.SchedulingCandidates)
	}
	// Immutable fields must remain unchanged.
	if vm.Spec.Region != "region-1" || vm.Spec.AZ != "az-1" {
		t.Errorf("immutable region/az changed: %q/%q", vm.Spec.Region, vm.Spec.AZ)
	}
	// The out-of-band domain must be preserved across the Nova spec overwrite.
	if vm.Spec.Nova.Ownership.Domain != "domain-1" {
		t.Errorf("domain = %q, want domain-1 preserved", vm.Spec.Nova.Ownership.Domain)
	}
}

func TestVirtualMachineHandlerUpdateBumpsOnIntentChange(t *testing.T) {
	scheme := vmTestScheme(t)
	old := metav1.NewTime(metav1.Now().Add(-time.Hour).Truncate(time.Second))
	existing := &vmopv1alpha1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "vm-uuid-1"},
		Spec: vmopv1alpha1.VMSpec{
			Region: "region-1",
			AZ:     "az-1",
			Cortex: &vmopv1alpha1.CortexSpec{
				SchedulingIntent: string(api.CreateIntent),
				SchedulingTime:   &old,
			},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&vmopv1alpha1.VirtualMachine{}).
		WithObjects(vmTestHypervisor("region-1"), existing).
		Build()
	h := &VirtualMachineHandler{Client: fakeClient}

	targetHost := "compute-1"
	// Same intent: the timestamp must be carried forward unchanged.
	if err := h.Upsert(context.Background(), vmTestResult(&targetHost), nil, vmTestRequest(), compute.PlacementRequest{Region: "region-1", AvailabilityZone: "az-1"}, api.CreateIntent); err != nil {
		t.Fatalf("Upsert same intent: %v", err)
	}
	vm := &vmopv1alpha1.VirtualMachine{}
	if err := fakeClient.Get(context.Background(), client.ObjectKey{Name: "vm-uuid-1"}, vm); err != nil {
		t.Fatalf("get vm: %v", err)
	}
	if !vm.Spec.Cortex.SchedulingTime.Equal(&old) {
		t.Errorf("SchedulingTime = %v, want preserved %v on unchanged intent", vm.Spec.Cortex.SchedulingTime, old)
	}

	// Changed intent: the timestamp must be bumped.
	if err := h.Upsert(context.Background(), vmTestResult(&targetHost), nil, vmTestRequest(), compute.PlacementRequest{Region: "region-1", AvailabilityZone: "az-1"}, api.LiveMigrationIntent); err != nil {
		t.Fatalf("Upsert new intent: %v", err)
	}
	if err := fakeClient.Get(context.Background(), client.ObjectKey{Name: "vm-uuid-1"}, vm); err != nil {
		t.Fatalf("get vm: %v", err)
	}
	if vm.Spec.Cortex.SchedulingTime.Equal(&old) {
		t.Error("expected SchedulingTime to be bumped on intent change")
	}
}

func TestVirtualMachineHandlerFailedScheduling(t *testing.T) {
	targetHost := "compute-1"
	tests := []struct {
		name            string
		existing        *vmopv1alpha1.VirtualMachine
		result          compute.PlacementResult
		schedErr        error
		wantError       string
		wantExplanation bool
		wantCandidates  int
	}{
		{
			name:            "no host found on initial placement creates vm",
			result:          vmTestResult(nil),
			wantError:       errNoValidHost.Error(),
			wantExplanation: true,
		},
		{
			name:      "pipeline error on initial placement creates vm",
			schedErr:  errors.New("pipeline not found"),
			wantError: "pipeline not found",
		},
		{
			name: "no host found on existing vm replaces candidates",
			existing: &vmopv1alpha1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "vm-uuid-1", Generation: 3},
				Spec: vmopv1alpha1.VMSpec{Region: "region-1", AZ: "az-1", Cortex: &vmopv1alpha1.CortexSpec{
					SchedulingCandidates: []corev1.ObjectReference{{Name: "compute-2"}},
				}},
			},
			result:          vmTestResult(nil),
			wantError:       errNoValidHost.Error(),
			wantExplanation: true,
		},
		{
			name: "successful scheduling clears previous error",
			existing: &vmopv1alpha1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "vm-uuid-1", Generation: 3},
				Spec: vmopv1alpha1.VMSpec{Region: "region-1", AZ: "az-1", Cortex: &vmopv1alpha1.CortexSpec{
					SchedulingError: errNoValidHost.Error(),
				}},
			},
			result:          vmTestResult(&targetHost),
			wantExplanation: true,
			wantCandidates:  1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(vmTestScheme(t))
			if tt.existing != nil {
				builder = builder.WithObjects(tt.existing)
			}
			fakeClient := builder.Build()
			h := &VirtualMachineHandler{Client: fakeClient}
			schedReq := compute.PlacementRequest{Region: "region-1", AvailabilityZone: "az-1"}
			if err := h.Upsert(context.Background(), tt.result, tt.schedErr, vmTestRequest(), schedReq, api.CreateIntent); err != nil {
				t.Fatalf("Upsert: %v", err)
			}
			vm := &vmopv1alpha1.VirtualMachine{}
			if err := fakeClient.Get(context.Background(), client.ObjectKey{Name: "vm-uuid-1"}, vm); err != nil {
				t.Fatalf("get vm: %v", err)
			}
			if vm.Spec.Cortex.SchedulingError != tt.wantError {
				t.Errorf("schedulingError = %q, want %q", vm.Spec.Cortex.SchedulingError, tt.wantError)
			}
			if got := vm.Spec.Cortex.SchedulingExplanation != ""; got != tt.wantExplanation {
				t.Errorf("explanation set = %v, want %v (%q)", got, tt.wantExplanation, vm.Spec.Cortex.SchedulingExplanation)
			}
			if len(vm.Spec.Cortex.SchedulingCandidates) != tt.wantCandidates {
				t.Errorf("candidates = %+v, want %d", vm.Spec.Cortex.SchedulingCandidates, tt.wantCandidates)
			}
			if vm.Spec.Cortex.SchedulingIntent != string(api.CreateIntent) || vm.Spec.Cortex.SchedulingTime == nil {
				t.Errorf("intent/time = %q/%v, want %q and stamped", vm.Spec.Cortex.SchedulingIntent, vm.Spec.Cortex.SchedulingTime, api.CreateIntent)
			}
			if tt.existing != nil && vm.Spec.Cortex.ScheduledGeneration != tt.existing.Generation {
				t.Errorf("scheduledGeneration = %d, want %d", vm.Spec.Cortex.ScheduledGeneration, tt.existing.Generation)
			}
		})
	}
}

func TestVirtualMachineHandlerMissingRegion(t *testing.T) {
	scheme := vmTestScheme(t)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	h := &VirtualMachineHandler{Client: fakeClient}

	targetHost := "compute-1"
	if err := h.Upsert(context.Background(), vmTestResult(&targetHost), nil, vmTestRequest(), compute.PlacementRequest{Region: "", AvailabilityZone: "az-1"}, api.CreateIntent); err == nil {
		t.Fatal("expected error for empty region, got nil")
	}
	vm := &vmopv1alpha1.VirtualMachine{}
	err := fakeClient.Get(context.Background(), client.ObjectKey{Name: "vm-uuid-1"}, vm)
	if !apierrors.IsNotFound(err) {
		t.Errorf("expected no vm created, get returned: %v", err)
	}
}
