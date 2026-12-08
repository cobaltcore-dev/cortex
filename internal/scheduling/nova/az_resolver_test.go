// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"fmt"
	"testing"

	api "github.com/cobaltcore-dev/cortex/api/external/nova"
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

func TestAZResolverRequestedZone(t *testing.T) {
	r := azTestResolver(t,
		azTestHypervisor("hv-a", "region-1", "az-a"),
		azTestHypervisor("hv-b", "region-1", "az-b"),
	)
	region, az, err := r.resolve(context.Background(), "vm-1", "az-b")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if region != "region-1" || az != "az-b" {
		t.Errorf("got region/az %q/%q, want region-1/az-b", region, az)
	}
}

func TestAZResolverExistingVMWins(t *testing.T) {
	existing := &vmv1alpha1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "vm-1"},
		Spec:       vmv1alpha1.VMSpec{Region: "region-stored", AZ: "az-stored"},
	}
	// The hypervisor inventory offers only other zones; the stored location must
	// win regardless, and even when the request carries a different az.
	r := azTestResolver(t,
		existing,
		azTestHypervisor("hv-a", "region-1", "az-a"),
		azTestHypervisor("hv-b", "region-1", "az-b"),
	)
	region, az, err := r.resolve(context.Background(), "vm-1", "az-a")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if region != "region-stored" || az != "az-stored" {
		t.Errorf("got region/az %q/%q, want region-stored/az-stored", region, az)
	}
}

func TestAZResolverRequestedZoneUnknown(t *testing.T) {
	r := azTestResolver(t, azTestHypervisor("hv-a", "region-1", "az-a"))
	if _, _, err := r.resolve(context.Background(), "vm-1", "az-missing"); err == nil {
		t.Fatal("expected error for unknown requested zone, got nil")
	}
}

func TestAZResolverNoZones(t *testing.T) {
	// A hypervisor without a region label cannot define a resolvable zone.
	r := azTestResolver(t, azTestHypervisor("hv-a", "", "az-a"))
	if _, _, err := r.resolve(context.Background(), "vm-1", ""); err == nil {
		t.Fatal("expected error when no zones are resolvable, got nil")
	}
}

func TestAZResolverDeterministic(t *testing.T) {
	r := azTestResolver(t,
		azTestHypervisor("hv-a", "region-1", "az-a"),
		azTestHypervisor("hv-b", "region-1", "az-b"),
		azTestHypervisor("hv-c", "region-1", "az-c"),
	)
	region, az1, err := r.resolve(context.Background(), "vm-stable", "")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if region != "region-1" {
		t.Errorf("region = %q, want region-1", region)
	}
	// Repeated resolution of the same VM id must land in the same zone.
	for range 5 {
		_, az2, err := r.resolve(context.Background(), "vm-stable", "")
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if az2 != az1 {
			t.Fatalf("non-deterministic zone: got %q then %q", az1, az2)
		}
	}
}

func TestAZResolverDistributesAcrossZones(t *testing.T) {
	r := azTestResolver(t,
		azTestHypervisor("hv-a", "region-1", "az-a"),
		azTestHypervisor("hv-b", "region-1", "az-b"),
		azTestHypervisor("hv-c", "region-1", "az-c"),
	)
	seen := map[string]int{}
	for i := range 300 {
		_, az, err := r.resolve(context.Background(), fmt.Sprintf("vm-%d", i), "")
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		seen[az]++
	}
	// With 300 distinct ids over 3 zones, each zone should receive a share.
	if len(seen) != 3 {
		t.Fatalf("expected placements in all 3 zones, got %v", seen)
	}
	for az, n := range seen {
		if n == 0 {
			t.Errorf("zone %q received no placements", az)
		}
	}
}

func TestAZResolverResolveWritesRequest(t *testing.T) {
	r := azTestResolver(t, azTestHypervisor("hv-a", "region-1", "az-a"))
	req := compute.PlacementRequest{
		InstanceUUID:     "vm-1",
		Intent:           api.CreateIntent,
		HypervisorFamily: api.HypervisorFamilyKVM,
	}
	if err := r.Resolve(context.Background(), &req); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if req.Region != "region-1" || req.AvailabilityZone != "az-a" {
		t.Errorf("request region/az = %q/%q, want region-1/az-a", req.Region, req.AvailabilityZone)
	}
}

func TestAZResolverResolveSkipsNonKVM(t *testing.T) {
	r := azTestResolver(t, azTestHypervisor("hv-a", "region-1", "az-a"))
	req := compute.PlacementRequest{
		InstanceUUID:     "vm-1",
		Intent:           api.CreateIntent,
		HypervisorFamily: api.HypervisorFamilyVMware,
	}
	if err := r.Resolve(context.Background(), &req); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if req.Region != "" || req.AvailabilityZone != "" {
		t.Errorf("expected no-op for non-KVM, got region/az %q/%q", req.Region, req.AvailabilityZone)
	}
}
