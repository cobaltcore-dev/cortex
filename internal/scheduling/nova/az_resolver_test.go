// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"fmt"
	"testing"

	api "github.com/cobaltcore-dev/cortex/api/external/nova"
	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/compute"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	vmv1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func azTestResolver(t *testing.T, objs ...client.Object) *azResolver {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(vmTestScheme(t)).WithObjects(objs...).Build()
	return &azResolver{Client: c}
}

func azTestHypervisor(name, region, az string) *hv1.Hypervisor {
	labels := map[string]string{}
	if region != "" {
		labels[corev1.LabelTopologyRegion] = region
	}
	if az != "" {
		labels[corev1.LabelTopologyZone] = az
	}
	return &hv1.Hypervisor{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

func azTestVM(name, region, az string) *vmv1alpha1.VirtualMachine {
	return &vmv1alpha1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       vmv1alpha1.VMSpec{Region: region, AZ: az},
	}
}

// TestAZResolverResolve covers the precedence logic: existing VM, then requested
// zone, then the error cases.
func TestAZResolverResolve(t *testing.T) {
	twoZones := []client.Object{
		azTestHypervisor("hv-a", "region-1", "az-a"),
		azTestHypervisor("hv-b", "region-1", "az-b"),
	}
	tests := []struct {
		name         string
		objects      []client.Object
		instanceUUID string
		requestedAZ  string
		wantRegion   string
		wantAZ       string
		wantErr      bool
	}{
		{
			name:        "requested zone honored",
			objects:     twoZones,
			requestedAZ: "az-b",
			wantRegion:  "region-1",
			wantAZ:      "az-b",
		},
		{
			// Stored location wins over a conflicting request and a disjoint inventory.
			name:         "existing vm wins",
			objects:      append([]client.Object{azTestVM("vm-1", "region-stored", "az-stored")}, twoZones...),
			instanceUUID: "vm-1",
			requestedAZ:  "az-a",
			wantRegion:   "region-stored",
			wantAZ:       "az-stored",
		},
		{
			name:        "unknown requested zone errors",
			objects:     twoZones,
			requestedAZ: "az-missing",
			wantErr:     true,
		},
		{
			// A hypervisor without a region label cannot define a resolvable zone.
			name:    "no resolvable zones errors",
			objects: []client.Object{azTestHypervisor("hv-a", "", "az-a")},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := azTestResolver(t, tt.objects...)
			region, az, err := r.resolve(context.Background(), tt.instanceUUID, tt.requestedAZ)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if region != tt.wantRegion || az != tt.wantAZ {
				t.Errorf("got region/az %q/%q, want %q/%q", region, az, tt.wantRegion, tt.wantAZ)
			}
		})
	}
}

// TestAZResolverSeededPick asserts the UUID-seeded fallback is both stable per
// VM (retries land in the same zone) and spread across zones for distinct VMs.
func TestAZResolverSeededPick(t *testing.T) {
	r := azTestResolver(t,
		azTestHypervisor("hv-a", "region-1", "az-a"),
		azTestHypervisor("hv-b", "region-1", "az-b"),
		azTestHypervisor("hv-c", "region-1", "az-c"),
	)
	_, first, err := r.resolve(context.Background(), "vm-stable", "")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	for range 5 {
		_, az, err := r.resolve(context.Background(), "vm-stable", "")
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if az != first {
			t.Fatalf("non-deterministic zone: got %q then %q", first, az)
		}
	}
	seen := map[string]int{}
	for i := range 300 {
		_, az, err := r.resolve(context.Background(), fmt.Sprintf("vm-%d", i), "")
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		seen[az]++
	}
	if len(seen) != 3 {
		t.Errorf("expected all 3 zones to receive placements, got %v", seen)
	}
}

// TestAZResolverGate asserts Resolve only writes a location for requests cortex
// owns a VM for (KVM family, Nova-driven intent), and no-ops otherwise.
func TestAZResolverGate(t *testing.T) {
	tests := []struct {
		name         string
		family       api.HypervisorFamily
		intent       v1alpha1.SchedulingIntent
		wantResolved bool
	}{
		{"kvm create resolves", api.HypervisorFamilyKVM, api.CreateIntent, true},
		{"kvm evacuate resolves", api.HypervisorFamilyKVM, api.EvacuateIntent, true},
		{"vmware skipped", api.HypervisorFamilyVMware, api.CreateIntent, false},
		{"non-nova intent skipped", api.HypervisorFamilyKVM, api.ReserveForCommittedResourceIntent, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := azTestResolver(t, azTestHypervisor("hv-a", "region-1", "az-a"))
			req := compute.PlacementRequest{InstanceUUID: "vm-1", Intent: tt.intent, HypervisorFamily: tt.family}
			if err := r.Resolve(context.Background(), &req); err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			resolved := req.Region != "" && req.AvailabilityZone != ""
			if resolved != tt.wantResolved {
				t.Fatalf("resolved=%v (region=%q az=%q), want resolved=%v", resolved, req.Region, req.AvailabilityZone, tt.wantResolved)
			}
			if tt.wantResolved && (req.Region != "region-1" || req.AvailabilityZone != "az-a") {
				t.Errorf("region/az = %q/%q, want region-1/az-a", req.Region, req.AvailabilityZone)
			}
		})
	}
}
