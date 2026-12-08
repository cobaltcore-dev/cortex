// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"fmt"
	"testing"

	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func azTestResolver(t *testing.T, hvs ...client.Object) AZResolver {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := hv1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme hv1: %v", err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hvs...).Build()
	return NewAZResolver(c)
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
	region, az, err := r.Resolve(context.Background(), "vm-1", "az-b")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if region != "region-1" || az != "az-b" {
		t.Errorf("got region/az %q/%q, want region-1/az-b", region, az)
	}
}

func TestAZResolverRequestedZoneUnknown(t *testing.T) {
	r := azTestResolver(t, azTestHypervisor("hv-a", "region-1", "az-a"))
	if _, _, err := r.Resolve(context.Background(), "vm-1", "az-missing"); err == nil {
		t.Fatal("expected error for unknown requested zone, got nil")
	}
}

func TestAZResolverNoZones(t *testing.T) {
	// A hypervisor without a region label cannot define a resolvable zone.
	r := azTestResolver(t, azTestHypervisor("hv-a", "", "az-a"))
	if _, _, err := r.Resolve(context.Background(), "vm-1", ""); err == nil {
		t.Fatal("expected error when no zones are resolvable, got nil")
	}
}

func TestAZResolverDeterministic(t *testing.T) {
	r := azTestResolver(t,
		azTestHypervisor("hv-a", "region-1", "az-a"),
		azTestHypervisor("hv-b", "region-1", "az-b"),
		azTestHypervisor("hv-c", "region-1", "az-c"),
	)
	region, az1, err := r.Resolve(context.Background(), "vm-stable", "")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if region != "region-1" {
		t.Errorf("region = %q, want region-1", region)
	}
	// Repeated resolution of the same VM id must land in the same zone.
	for range 5 {
		_, az2, err := r.Resolve(context.Background(), "vm-stable", "")
		if err != nil {
			t.Fatalf("Resolve: %v", err)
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
		_, az, err := r.Resolve(context.Background(), fmt.Sprintf("vm-%d", i), "")
		if err != nil {
			t.Fatalf("Resolve: %v", err)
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
