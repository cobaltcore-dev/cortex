// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"
	"errors"
	"testing"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// ============================================================================
// Fake VMSource
// ============================================================================

type fakeVMSource struct {
	vms []reservations.VM
	err error
}

func (f *fakeVMSource) ListVMs(_ context.Context) ([]reservations.VM, error) {
	return f.vms, f.err
}
func (f *fakeVMSource) ListVMsByProject(_ context.Context, _ string) ([]reservations.VM, error) {
	return f.vms, f.err
}
func (f *fakeVMSource) ListVMsOnHypervisors(_ context.Context, _ *hv1.HypervisorList, _ bool) ([]reservations.VM, error) {
	return f.vms, f.err
}
func (f *fakeVMSource) GetVM(_ context.Context, uuid string) (*reservations.VM, error) {
	for i := range f.vms {
		if f.vms[i].UUID == uuid {
			return &f.vms[i], nil
		}
	}
	return nil, nil
}
func (f *fakeVMSource) IsServerActive(_ context.Context, _ string) (bool, error) {
	return false, nil
}
func (f *fakeVMSource) GetDeletedVMInfo(_ context.Context, _ string) (*reservations.DeletedVMInfo, error) {
	return nil, nil
}

// ============================================================================
// Helpers
// ============================================================================

func paygScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add v1alpha1 scheme: %v", err)
	}
	if err := hv1.AddToScheme(s); err != nil {
		t.Fatalf("add hv1 scheme: %v", err)
	}
	return s
}

func hvWithInstances(name, az string, instances ...hv1.Instance) *hv1.Hypervisor { //nolint:unparam
	return &hv1.Hypervisor{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{"topology.kubernetes.io/zone": az},
		},
		Status: hv1.HypervisorStatus{Instances: instances},
	}
}

func activeInstance(id string) hv1.Instance {
	return hv1.Instance{ID: id, Name: id, Active: true}
}

func inactiveInstance(id string) hv1.Instance {
	return hv1.Instance{ID: id, Name: id, Active: false}
}

func vmOnHV(uuid, hvName, flavorName string, memMB uint64) reservations.VM { //nolint:unparam
	return reservations.VM{
		UUID:              uuid,
		FlavorName:        flavorName,
		CurrentHypervisor: hvName,
		Resources: map[string]resource.Quantity{
			string(hv1.ResourceMemory): *resource.NewQuantity(int64(memMB)*1024*1024, resource.BinarySI), //nolint:gosec
		},
	}
}

func reservationWithAlloc(name, vmUUID string, memMB uint64) *v1alpha1.Reservation {
	return &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.ReservationSpec{
			Type:                         v1alpha1.ReservationTypeCommittedResource,
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{CommitmentUUID: "other-cr"},
		},
		Status: v1alpha1.ReservationStatus{
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationStatus{
				Allocation: map[string]v1alpha1.CommittedResourceAllocation{
					vmUUID: {
						ObjectRef: corev1.ObjectReference{Name: vmUUID},
						Resources: map[hv1.ResourceName]resource.Quantity{
							hv1.ResourceMemory: *resource.NewQuantity(int64(memMB)*1024*1024, resource.BinarySI), //nolint:gosec
						},
					},
				},
			},
		},
	}
}

func reservationWithAllocCPU(name, vmUUID string, memMB uint64, cpuCores int64) *v1alpha1.Reservation {
	return &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.ReservationSpec{
			Type:                         v1alpha1.ReservationTypeCommittedResource,
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{CommitmentUUID: "other-cr"},
		},
		Status: v1alpha1.ReservationStatus{
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationStatus{
				Allocation: map[string]v1alpha1.CommittedResourceAllocation{
					vmUUID: {
						ObjectRef: corev1.ObjectReference{Name: vmUUID},
						Resources: map[hv1.ResourceName]resource.Quantity{
							hv1.ResourceMemory: *resource.NewQuantity(int64(memMB)*1024*1024, resource.BinarySI), //nolint:gosec
							hv1.ResourceCPU:    *resource.NewQuantity(cpuCores, resource.DecimalSI),
						},
					},
				},
			},
		},
	}
}

func buildPaygClient(t *testing.T, objs ...client.Object) client.Client {
	return fake.NewClientBuilder().
		WithScheme(paygScheme(t)).
		WithObjects(objs...).
		WithIndex(&v1alpha1.Reservation{}, idxReservationByAllocationVMUUID, func(obj client.Object) []string {
			res, ok := obj.(*v1alpha1.Reservation)
			if !ok || res.Status.CommittedResourceReservation == nil {
				return nil
			}
			var uuids []string
			for vmUUID := range res.Status.CommittedResourceReservation.Allocation {
				uuids = append(uuids, vmUUID)
			}
			return uuids
		}).
		Build()
}

// ============================================================================
// Tests: filterPaygCandidates
// ============================================================================

func TestFilterPaygCandidates(t *testing.T) {
	fg := testFlavorGroup() // flavors: large=32GiB/16vCPU, medium=16GiB/8vCPU, small=8GiB/4vCPU

	tests := []struct {
		name             string
		hv               *hv1.Hypervisor
		vms              []reservations.VM
		extraObjs        []*v1alpha1.Reservation // reservations with pre-existing allocations
		wantVMIDs        []string                // expected candidate UUIDs in order (largest-remaining-first)
		wantCount        int
		wantRemaining    map[string]uint64 // optional: check RemainingMemoryMB per VMID
		wantRemainingCPU map[string]int64  // optional: check RemainingCPUCores() per VMID
	}{
		{
			name:          "VM matches project and flavor group, not allocated — included",
			hv:            hvWithInstances("host-1", "az-1", activeInstance("vm-a")),
			vms:           []reservations.VM{vmOnHV("vm-a", "host-1", "small", 8192)},
			wantVMIDs:     []string{"vm-a"},
			wantRemaining: map[string]uint64{"vm-a": 8192},
		},
		{
			name:      "VM fully allocated in Reservation.Status.allocation — excluded",
			hv:        hvWithInstances("host-1", "az-1", activeInstance("vm-a")),
			vms:       []reservations.VM{vmOnHV("vm-a", "host-1", "small", 8192)},
			extraObjs: []*v1alpha1.Reservation{reservationWithAlloc("res-1", "vm-a", 8192)},
			wantCount: 0,
		},
		{
			name:          "VM partially allocated — included with reduced remaining",
			hv:            hvWithInstances("host-1", "az-1", activeInstance("vm-a")),
			vms:           []reservations.VM{vmOnHV("vm-a", "host-1", "small", 8192)},
			extraObjs:     []*v1alpha1.Reservation{reservationWithAlloc("res-1", "vm-a", 4096)},
			wantVMIDs:     []string{"vm-a"},
			wantRemaining: map[string]uint64{"vm-a": 4096},
		},
		{
			name:      "VM flavor not in flavor group — excluded",
			hv:        hvWithInstances("host-1", "az-1", activeInstance("vm-a")),
			vms:       []reservations.VM{vmOnHV("vm-a", "host-1", "unknown-flavor", 8192)},
			wantCount: 0,
		},
		{
			name:      "VM not active in HV CRD Status.Instances — excluded",
			hv:        hvWithInstances("host-1", "az-1", inactiveInstance("vm-a")),
			vms:       []reservations.VM{vmOnHV("vm-a", "host-1", "small", 8192)},
			wantCount: 0,
		},
		{
			name:      "VM not present in HV CRD instances at all — excluded",
			hv:        hvWithInstances("host-1", "az-1"), // no instances
			vms:       []reservations.VM{vmOnHV("vm-a", "host-1", "small", 8192)},
			wantCount: 0,
		},
		{
			name:      "empty VM list — returns empty, no error",
			hv:        hvWithInstances("host-1", "az-1", activeInstance("vm-a")),
			vms:       nil,
			wantCount: 0,
		},
		{
			name: "multiple VMs — fully allocated excluded, partial and unallocated included, sorted descending by remaining",
			hv: hvWithInstances("host-1", "az-1",
				activeInstance("vm-small"),
				activeInstance("vm-medium"),
				activeInstance("vm-large"),
				activeInstance("vm-full"),
				activeInstance("vm-partial"),
			),
			vms: []reservations.VM{
				vmOnHV("vm-small", "host-1", "small", 8192),
				vmOnHV("vm-medium", "host-1", "medium", 16384),
				vmOnHV("vm-large", "host-1", "large", 32768),
				vmOnHV("vm-full", "host-1", "small", 8192),
				vmOnHV("vm-partial", "host-1", "medium", 16384),
			},
			extraObjs: []*v1alpha1.Reservation{
				reservationWithAlloc("res-full", "vm-full", 8192),       // fully consumed
				reservationWithAlloc("res-partial", "vm-partial", 8192), // half consumed
			},
			// remaining: large=32768, medium=16384, partial=8192, small=8192 (partial < small by UUID tie-break)
			wantVMIDs: []string{"vm-large", "vm-medium", "vm-partial", "vm-small"},
			wantRemaining: map[string]uint64{
				"vm-large":   32768,
				"vm-medium":  16384,
				"vm-partial": 8192,
				"vm-small":   8192,
			},
		},
		{
			// large flavor: 32GiB / 16 vCPUs; no prior allocation → RemainingCPUCores = 16
			name:             "RemainingCPUCores set to flavor VCPUs when no allocation exists",
			hv:               hvWithInstances("host-1", "az-1", activeInstance("vm-a")),
			vms:              []reservations.VM{vmOnHV("vm-a", "host-1", "large", 32768)},
			wantVMIDs:        []string{"vm-a"},
			wantRemainingCPU: map[string]int64{"vm-a": 16},
		},
		{
			// large flavor: 32GiB / 16 vCPUs; allocation consumed 8 cores → RemainingCPUCores = 8
			name: "RemainingCPUCores reduced by partial CPU allocation",
			hv:   hvWithInstances("host-1", "az-1", activeInstance("vm-a")),
			vms:  []reservations.VM{vmOnHV("vm-a", "host-1", "large", 32768)},
			extraObjs: []*v1alpha1.Reservation{
				reservationWithAllocCPU("res-1", "vm-a", 16384, 8), // 16GiB + 8 cores allocated
			},
			wantVMIDs:        []string{"vm-a"},
			wantRemainingCPU: map[string]int64{"vm-a": 8},
			wantRemaining:    map[string]uint64{"vm-a": 32768 - 16384},
		},
		{
			// large flavor: 32GiB / 16 vCPUs; all 16 cores allocated but only half memory →
			// RemainingCPUCores = 0 but the VM is still returned (memory not exhausted).
			// selectLocalCandidate's CPU gate filters it at selection time.
			name: "RemainingCPUCores=0 when all cores allocated; VM still returned because memory remains",
			hv:   hvWithInstances("host-1", "az-1", activeInstance("vm-a")),
			vms:  []reservations.VM{vmOnHV("vm-a", "host-1", "large", 32768)},
			extraObjs: []*v1alpha1.Reservation{
				reservationWithAllocCPU("res-1", "vm-a", 16384, 16), // half memory, all CPU allocated
			},
			wantVMIDs:        []string{"vm-a"},
			wantRemainingCPU: map[string]int64{"vm-a": 0},
			wantRemaining:    map[string]uint64{"vm-a": 32768 - 16384},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			allocatedResources := make(map[string]map[hv1.ResourceName]resource.Quantity)
			for _, res := range tc.extraObjs {
				if res.Status.CommittedResourceReservation == nil {
					continue
				}
				for vmUUID, alloc := range res.Status.CommittedResourceReservation.Allocation {
					if allocatedResources[vmUUID] == nil {
						allocatedResources[vmUUID] = make(map[hv1.ResourceName]resource.Quantity)
					}
					for resType, qty := range alloc.Resources {
						existing := allocatedResources[vmUUID][resType]
						existing.Add(qty)
						allocatedResources[vmUUID][resType] = existing
					}
				}
			}

			candidates := filterPaygCandidates(tc.hv.Name, tc.hv, tc.vms, fg, allocatedResources)

			if tc.wantVMIDs != nil {
				if len(candidates) != len(tc.wantVMIDs) {
					t.Fatalf("want %d candidates, got %d: %v", len(tc.wantVMIDs), len(candidates), candidates)
				}
				for i, want := range tc.wantVMIDs {
					if candidates[i].VMID != want {
						t.Errorf("candidates[%d]: want VMID %q, got %q", i, want, candidates[i].VMID)
					}
				}
			} else if len(candidates) != tc.wantCount {
				t.Errorf("want %d candidates, got %d", tc.wantCount, len(candidates))
			}

			for _, c := range candidates {
				if wantRem, ok := tc.wantRemaining[c.VMID]; ok {
					if c.RemainingMemoryMB() != wantRem {
						t.Errorf("candidate %q: want RemainingMemoryMB %d, got %d", c.VMID, wantRem, c.RemainingMemoryMB())
					}
				}
				if wantCPU, ok := tc.wantRemainingCPU[c.VMID]; ok {
					if c.RemainingCPUCores() != wantCPU {
						t.Errorf("candidate %q: want RemainingCPUCores %d, got %d", c.VMID, wantCPU, c.RemainingCPUCores())
					}
				}
			}
		})
	}
}

// ============================================================================
// Tests: ScanAZForPaygCandidates
// ============================================================================

func TestScanAZForPaygCandidates(t *testing.T) {
	fg := testFlavorGroup()

	tests := []struct {
		name        string
		hvs         []*hv1.Hypervisor
		vmSourceVMs []reservations.VM
		vmSourceErr error
		az          string
		projectID   string
		wantHVs     []string // HV names expected in result (non-empty candidate lists)
		wantErr     bool
	}{
		{
			name:        "HV in AZ with matching PAYG VM — returned",
			hvs:         []*hv1.Hypervisor{hvWithInstances("host-1", "az-1", activeInstance("vm-a"))},
			vmSourceVMs: []reservations.VM{vmOnHV("vm-a", "host-1", "small", 8192)},
			az:          "az-1",
			projectID:   "project-1",
			wantHVs:     []string{"host-1"},
		},
		{
			name:        "HV in different AZ — not returned",
			hvs:         []*hv1.Hypervisor{hvWithInstances("host-1", "az-2", activeInstance("vm-a"))},
			vmSourceVMs: []reservations.VM{vmOnHV("vm-a", "host-1", "small", 8192)},
			az:          "az-1",
			projectID:   "project-1",
			wantHVs:     nil,
		},
		{
			name:        "VMSource returns error — propagated",
			hvs:         []*hv1.Hypervisor{hvWithInstances("host-1", "az-1", activeInstance("vm-a"))},
			vmSourceErr: errors.New("db error"),
			az:          "az-1",
			projectID:   "project-1",
			wantErr:     true,
		},
		{
			name:      "no HVs in AZ — returns nil, no error",
			hvs:       []*hv1.Hypervisor{},
			az:        "az-1",
			projectID: "project-1",
			wantHVs:   nil,
		},
		{
			name:        "VMSource returns no VMs — returns empty, no error",
			hvs:         []*hv1.Hypervisor{hvWithInstances("host-1", "az-1", activeInstance("vm-a"))},
			vmSourceVMs: nil,
			az:          "az-1",
			projectID:   "project-1",
			wantHVs:     nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objs := make([]client.Object, len(tc.hvs))
			for i, hv := range tc.hvs {
				objs[i] = hv
			}
			k8sClient := buildPaygClient(t, objs...)
			vmSource := &fakeVMSource{vms: tc.vmSourceVMs, err: tc.vmSourceErr}

			result, err := ScanAZForPaygCandidates(context.Background(), k8sClient, vmSource, tc.az, tc.projectID, fg)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			for _, hvName := range tc.wantHVs {
				if _, ok := result[hvName]; !ok {
					t.Errorf("expected candidates for HV %q, not present in result", hvName)
				}
			}
			// No unexpected HVs.
			for hvName := range result {
				found := false
				for _, want := range tc.wantHVs {
					if want == hvName {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("unexpected HV %q in result", hvName)
				}
			}
		})
	}
}

// ============================================================================
// Tests: selectLocalCandidate — CPU gate
// ============================================================================

func paygCandidateWithCPU(vmID, hvName, flavorName string, totalMB, totalCPU, allocatedMB uint64, allocatedCPU int64) PAYGCandidate { //nolint:unparam
	c := PAYGCandidate{
		VMID:       vmID,
		HVName:     hvName,
		FlavorName: flavorName,
		MemoryMB:   totalMB,
		CPUCores:   int64(totalCPU), //nolint:gosec
	}
	if allocatedMB > 0 || allocatedCPU > 0 {
		c.AllocatedResources = make(map[hv1.ResourceName]resource.Quantity)
		if allocatedMB > 0 {
			c.AllocatedResources[hv1.ResourceMemory] = *resource.NewQuantity(int64(allocatedMB)*1024*1024, resource.BinarySI) //nolint:gosec
		}
		if allocatedCPU > 0 {
			c.AllocatedResources[hv1.ResourceCPU] = *resource.NewQuantity(allocatedCPU, resource.DecimalSI)
		}
	}
	return c
}

func TestSelectLocalCandidateCPU(t *testing.T) {
	tests := []struct {
		name        string
		candidates  map[string]PAYGCandidate
		targetMB    uint64
		ascending   bool
		requiredCPU int64
		wantNil     bool   // expect nil return
		wantVMID    string // expected chosen VMID when non-nil
	}{
		{
			// requiredCPU=0: no CPU gate; existing ascending selection unchanged.
			name: "requiredCPU=0 selects purely on memory (backward-compatible)",
			candidates: map[string]PAYGCandidate{
				"vm-full-cpu": paygCandidateWithCPU("vm-full-cpu", "h1", "large", 32768, 16, 0, 16), // RemainingCPUCores=0
				"vm-ok":       paygCandidateWithCPU("vm-ok", "h1", "large", 32768, 16, 0, 0),        // RemainingCPUCores=16
			},
			targetMB:    16384,
			ascending:   true,
			requiredCPU: 0,             // no CPU filter
			wantVMID:    "vm-full-cpu", // sorted ascending by remaining memory; both equal, UUID tie-break
		},
		{
			// VM with fully-committed CPU is excluded when requiredCPU > 0.
			name: "fully-committed CPU VM excluded when requiredCPU>0",
			candidates: map[string]PAYGCandidate{
				"vm-full-cpu": paygCandidateWithCPU("vm-full-cpu", "h1", "large", 32768, 16, 0, 16), // RemainingCPUCores=0
			},
			targetMB:    16384,
			ascending:   true,
			requiredCPU: 16,
			wantNil:     true,
		},
		{
			// VM with partial CPU (RemainingCPUCores >= requiredCPU) is selectable.
			name: "partially-committed CPU VM selected when RemainingCPUCores >= requiredCPU",
			candidates: map[string]PAYGCandidate{
				"vm-partial": paygCandidateWithCPU("vm-partial", "h1", "large", 32768, 16, 0, 8), // RemainingCPUCores=8
			},
			targetMB:    16384,
			ascending:   true,
			requiredCPU: 8,
			wantVMID:    "vm-partial",
		},
		{
			// When one candidate has insufficient CPU and another has enough, the one with
			// enough CPU is chosen even though the other has the same memory remaining.
			name: "candidate with insufficient CPU skipped; candidate with enough CPU chosen",
			candidates: map[string]PAYGCandidate{
				"vm-no-cpu":  paygCandidateWithCPU("vm-no-cpu", "h1", "large", 32768, 16, 0, 16), // RemainingCPUCores=0
				"vm-has-cpu": paygCandidateWithCPU("vm-has-cpu", "h1", "large", 32768, 16, 0, 0), // RemainingCPUCores=16
			},
			targetMB:    16384,
			ascending:   true,
			requiredCPU: 16,
			wantVMID:    "vm-has-cpu",
		},
		{
			// All candidates fail the CPU gate → nil returned.
			name: "all candidates fail CPU gate → nil",
			candidates: map[string]PAYGCandidate{
				"vm-a": paygCandidateWithCPU("vm-a", "h1", "large", 32768, 16, 0, 16), // RemainingCPUCores=0
				"vm-b": paygCandidateWithCPU("vm-b", "h1", "medium", 16384, 8, 0, 8),  // RemainingCPUCores=0
			},
			targetMB:    8192,
			ascending:   true,
			requiredCPU: 4,
			wantNil:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chosen, _ := selectLocalCandidate(tc.candidates, tc.targetMB, tc.ascending, tc.requiredCPU)
			if tc.wantNil {
				if chosen != nil {
					t.Errorf("want nil, got candidate VMID %q", chosen.VMID)
				}
				return
			}
			if chosen == nil {
				t.Fatal("want non-nil candidate, got nil")
			}
			if chosen.VMID != tc.wantVMID {
				t.Errorf("want VMID %q, got %q", tc.wantVMID, chosen.VMID)
			}
		})
	}
}
