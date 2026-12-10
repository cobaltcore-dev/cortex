// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"testing"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Test helper: creates a minimal flavor group for testing
func testFlavorGroup() compute.FlavorGroupFeature {
	return compute.FlavorGroupFeature{
		Name: "test-group",
		Flavors: []compute.FlavorInGroup{
			{Name: "large", VCPUs: 16, MemoryMB: 32768, DiskGB: 100},
			{Name: "medium", VCPUs: 8, MemoryMB: 16384, DiskGB: 50},
			{Name: "small", VCPUs: 4, MemoryMB: 8192, DiskGB: 25},
		},
		SmallestFlavor: compute.FlavorInGroup{
			Name: "small", VCPUs: 4, MemoryMB: 8192, DiskGB: 25,
		},
		LargestFlavor: compute.FlavorInGroup{
			Name: "large", VCPUs: 16, MemoryMB: 32768, DiskGB: 100,
		},
	}
}

func TestFromCommitment_CalculatesMemoryCorrectly(t *testing.T) {
	commitment := Commitment{
		UUID:         "test-uuid",
		ProjectID:    "project-1",
		ResourceName: "hw_version_test-group_ram",
		Amount:       5,
	}

	// Variable-ratio group: RAMUnitMiB = 1024 (1 GiB per unit)
	state, err := FromCommitment(commitment, 1024)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify basic fields
	if state.CommitmentUUID != "test-uuid" {
		t.Errorf("expected UUID test-uuid, got %s", state.CommitmentUUID)
	}
	if state.ProjectID != "project-1" {
		t.Errorf("expected ProjectID project-1, got %s", state.ProjectID)
	}
	if state.FlavorGroupName != "test-group" {
		t.Errorf("expected FlavorGroupName test-group, got %s", state.FlavorGroupName)
	}

	// 5 units × 1024 MiB = 5 GiB
	expectedMemory := int64(5) * (1 << 30)
	if state.TotalMemoryBytes != expectedMemory {
		t.Errorf("expected memory %d, got %d", expectedMemory, state.TotalMemoryBytes)
	}

	// Fixed-ratio group: RAMUnitMiB = 8192 (8 GiB per unit, e.g. SmallestFlavor.MemoryMB = 8192)
	stateFixed, err := FromCommitment(commitment, 8192)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 5 units × 8192 MiB = 40 GiB
	expectedFixed := int64(5) * 8192 * (1 << 20)
	if stateFixed.TotalMemoryBytes != expectedFixed {
		t.Errorf("fixed-ratio: expected memory %d, got %d", expectedFixed, stateFixed.TotalMemoryBytes)
	}
}

func TestFromCommitment_InvalidResourceName(t *testing.T) {
	commitment := Commitment{
		UUID:         "test-uuid",
		ProjectID:    "project-1",
		ResourceName: "invalid_resource_name", // missing "ram_" prefix
		Amount:       1,
	}

	_, err := FromCommitment(commitment, 1024)
	if err == nil {
		t.Fatal("expected error for invalid resource name, got nil")
	}
}

func TestFromReservations_SumsMemoryCorrectly(t *testing.T) {
	reservations := []v1alpha1.Reservation{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "commitment-abc123-0",
			},
			Spec: v1alpha1.ReservationSpec{
				Resources: map[hv1.ResourceName]resource.Quantity{
					hv1.ResourceMemory: *resource.NewQuantity(8*1024*1024*1024, resource.BinarySI), // 8 GiB
				},
				CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{
					ProjectID:      "project-1",
					ResourceGroup:  "test-group",
					CommitmentUUID: "abc123",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "commitment-abc123-1",
			},
			Spec: v1alpha1.ReservationSpec{
				Resources: map[hv1.ResourceName]resource.Quantity{
					hv1.ResourceMemory: *resource.NewQuantity(16*1024*1024*1024, resource.BinarySI), // 16 GiB
				},
				CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{
					ProjectID:      "project-1",
					ResourceGroup:  "test-group",
					CommitmentUUID: "abc123",
				},
			},
		},
	}

	state, err := FromReservations(reservations)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify fields extracted from first reservation
	if state.CommitmentUUID != "abc123" {
		t.Errorf("expected UUID abc123, got %s", state.CommitmentUUID)
	}
	if state.ProjectID != "project-1" {
		t.Errorf("expected ProjectID project-1, got %s", state.ProjectID)
	}
	if state.FlavorGroupName != "test-group" {
		t.Errorf("expected FlavorGroupName test-group, got %s", state.FlavorGroupName)
	}

	// Verify memory is summed correctly: 8 GiB + 16 GiB = 24 GiB
	expectedMemory := int64(24 * 1024 * 1024 * 1024)
	if state.TotalMemoryBytes != expectedMemory {
		t.Errorf("expected memory %d, got %d", expectedMemory, state.TotalMemoryBytes)
	}
}

func TestFromReservations_EmptyList(t *testing.T) {
	_, err := FromReservations([]v1alpha1.Reservation{})
	if err == nil {
		t.Fatal("expected error for empty reservation list, got nil")
	}
}

func TestFromReservations_SkipsInconsistentFlavorGroup(t *testing.T) {
	reservations := []v1alpha1.Reservation{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "commitment-abc123-0",
			},
			Spec: v1alpha1.ReservationSpec{
				Resources: map[hv1.ResourceName]resource.Quantity{
					hv1.ResourceMemory: *resource.NewQuantity(8*1024*1024*1024, resource.BinarySI),
				},
				CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{
					ProjectID:      "project-1",
					ResourceGroup:  "test-group",
					CommitmentUUID: "abc123",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "commitment-abc123-1",
			},
			Spec: v1alpha1.ReservationSpec{
				Resources: map[hv1.ResourceName]resource.Quantity{
					hv1.ResourceMemory: *resource.NewQuantity(16*1024*1024*1024, resource.BinarySI),
				},
				CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{
					ProjectID:      "project-1",
					ResourceGroup:  "wrong-group", // Different flavor group
					CommitmentUUID: "abc123",
				},
			},
		},
	}

	state, err := FromReservations(reservations)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Should only count first reservation with matching flavor group
	expectedMemory := int64(8 * 1024 * 1024 * 1024)
	if state.TotalMemoryBytes != expectedMemory {
		t.Errorf("expected memory %d (ignoring inconsistent reservation), got %d",
			expectedMemory, state.TotalMemoryBytes)
	}
}

func TestFromReservations_MixedCommitmentUUIDs(t *testing.T) {
	reservations := []v1alpha1.Reservation{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "commitment-abc123-0",
			},
			Spec: v1alpha1.ReservationSpec{
				CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{
					ProjectID:      "project-1",
					ResourceGroup:  "test-group",
					CommitmentUUID: "abc123",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "commitment-xyz789-0", // Different commitment UUID
			},
			Spec: v1alpha1.ReservationSpec{
				CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{
					ProjectID:      "project-1",
					ResourceGroup:  "test-group",
					CommitmentUUID: "xyz789", // Different commitment UUID
				},
			},
		},
	}

	_, err := FromReservations(reservations)
	if err == nil {
		t.Fatal("expected error for mixed commitment UUIDs, got nil")
	}
}

func TestFromReservations_NonCommittedResourceType(t *testing.T) {
	reservations := []v1alpha1.Reservation{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "commitment-abc123-0",
			},
			Spec: v1alpha1.ReservationSpec{
				Type: v1alpha1.ReservationTypeFailover, // Wrong type
			},
		},
	}

	_, err := FromReservations(reservations)
	if err == nil {
		t.Fatal("expected error for non-CR reservation type, got nil")
	}
}

func TestGetFlavorGroupNameFromResource_Valid(t *testing.T) {
	// Test valid resource names with underscores in flavor group
	name, err := GetFlavorGroupNameFromResource("hw_version_hana_medium_v2_ram")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if name != "hana_medium_v2" {
		t.Errorf("expected hana_medium_v2, got %s", name)
	}
}

func TestGetFlavorGroupNameFromResource_Invalid(t *testing.T) {
	invalidCases := []string{
		"ram_2101",        // old format
		"invalid",         // completely wrong
		"hw_version__ram", // empty group name
		"hw_version_2101", // missing suffix
	}
	for _, input := range invalidCases {
		if _, err := GetFlavorGroupNameFromResource(input); err == nil {
			t.Errorf("expected error for %q, got nil", input)
		}
	}
}

func TestResourceNameRoundTrip(t *testing.T) {
	// Test that ResourceNameRAM and GetFlavorGroupNameFromResource are inverses
	for _, groupName := range []string{"2101", "hana_1", "hana_medium_v2"} {
		resourceName := ResourceNameRAM(groupName)
		recovered, err := GetFlavorGroupNameFromResource(resourceName)
		if err != nil {
			t.Fatalf("round-trip failed for %q: %v", groupName, err)
		}
		if recovered != groupName {
			t.Errorf("round-trip mismatch: %q -> %q -> %q", groupName, resourceName, recovered)
		}
	}
}

func TestGetFlavorGroupAndTypeFromResource_RAM(t *testing.T) {
	group, rtype, err := GetFlavorGroupAndTypeFromResource("hw_version_hana_medium_v2_ram")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if group != "hana_medium_v2" {
		t.Errorf("expected hana_medium_v2, got %s", group)
	}
	if rtype != v1alpha1.CommittedResourceTypeMemory {
		t.Errorf("expected CommittedResourceTypeMemory, got %s", rtype)
	}
}

func TestGetFlavorGroupAndTypeFromResource_Cores(t *testing.T) {
	group, rtype, err := GetFlavorGroupAndTypeFromResource("hw_version_2101_cores")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if group != "2101" {
		t.Errorf("expected 2101, got %s", group)
	}
	if rtype != v1alpha1.CommittedResourceTypeCores {
		t.Errorf("expected CommittedResourceTypeCores, got %s", rtype)
	}
}

func TestGetFlavorGroupAndTypeFromResource_Invalid(t *testing.T) {
	invalidCases := []string{
		"invalid",                   // no prefix
		"hw_version__ram",           // empty group
		"hw_version__cores",         // empty group
		"hw_version_2101_instances", // unsupported suffix
		"hw_version_2101",           // no suffix
	}
	for _, input := range invalidCases {
		if _, _, err := GetFlavorGroupAndTypeFromResource(input); err == nil {
			t.Errorf("expected error for %q, got nil", input)
		}
	}
}

func TestFromCommittedResource_Cores(t *testing.T) {
	cr := v1alpha1.CommittedResource{
		Spec: v1alpha1.CommittedResourceSpec{
			CommitmentUUID:   "test-uuid-1234",
			ProjectID:        "project-1",
			DomainID:         "domain-1",
			FlavorGroupName:  "2101",
			ResourceType:     v1alpha1.CommittedResourceTypeCores,
			Amount:           *resource.NewQuantity(8, resource.DecimalSI),
			AvailabilityZone: "test-az",
		},
	}
	state, err := FromCommittedResource(cr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if state.ResourceType != v1alpha1.CommittedResourceTypeCores {
		t.Errorf("expected ResourceType cores, got %s", state.ResourceType)
	}
	if state.TotalCores != 8 {
		t.Errorf("expected TotalCores 8, got %d", state.TotalCores)
	}
	if state.TotalMemoryBytes != 0 {
		t.Errorf("expected TotalMemoryBytes 0 for cores CR, got %d", state.TotalMemoryBytes)
	}
}
