// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package capacity

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"testing"
	"time"

	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	schedulerapi "github.com/cobaltcore-dev/cortex/api/external/nova"
	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	sched "github.com/cobaltcore-dev/cortex/internal/scheduling/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/lib"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
)

// newTestScheme returns a runtime.Scheme with all required types registered.
func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add v1alpha1 scheme: %v", err)
	}
	if err := hv1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add hypervisor scheme: %v", err)
	}
	return s
}

// newFlavorGroupKnowledge creates a ready Knowledge CRD with a single flavor group.
func newFlavorGroupKnowledge(t *testing.T, groupName string, smallestMemoryMB uint64) *v1alpha1.Knowledge {
	t.Helper()
	smallestFlavor := compute.FlavorInGroup{
		Name:       groupName + "-small",
		MemoryMB:   smallestMemoryMB,
		VCPUs:      2,
		ExtraSpecs: map[string]string{"hw:cpu_policy": "dedicated"},
	}
	features := []compute.FlavorGroupFeature{
		{
			Name:           groupName,
			SmallestFlavor: smallestFlavor,
			Flavors:        []compute.FlavorInGroup{smallestFlavor},
		},
	}
	raw, err := v1alpha1.BoxFeatureList(features)
	if err != nil {
		t.Fatalf("failed to box features: %v", err)
	}
	return &v1alpha1.Knowledge{
		ObjectMeta: metav1.ObjectMeta{Name: "flavor-groups"},
		Spec: v1alpha1.KnowledgeSpec{
			SchedulingDomain: v1alpha1.SchedulingDomainNova,
			Extractor:        v1alpha1.KnowledgeExtractorSpec{Name: "flavor_groups"},
		},
		Status: v1alpha1.KnowledgeStatus{
			Raw: raw,
			Conditions: []metav1.Condition{
				{
					Type:   v1alpha1.KnowledgeConditionReady,
					Status: metav1.ConditionTrue,
					Reason: "ExtractorSucceeded",
				},
			},
		},
	}
}

// newHypervisor creates a Hypervisor CRD with a topology AZ label, memory and CPU effective capacity.
func newHypervisor(name, az string, memoryBytes int64) *hv1.Hypervisor {
	hv := &hv1.Hypervisor{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{"topology.kubernetes.io/zone": az},
		},
	}
	if memoryBytes > 0 {
		memQty := resource.NewQuantity(memoryBytes, resource.BinarySI)
		cpuQty := resource.NewQuantity(128, resource.DecimalSI) // generous CPU so memory is the binding constraint
		hv.Status.EffectiveCapacity = map[hv1.ResourceName]resource.Quantity{
			hv1.ResourceMemory: *memQty,
			hv1.ResourceCPU:    *cpuQty,
		}
	}
	return hv
}

// fakePipeline returns a fixed ordered-host list (modelling a scheduler run).
type fakePipeline struct{ hosts []string }

func (p fakePipeline) Run(sched.PlacementRequest) (sched.PlacementResult, error) {
	return sched.PlacementResult{OrderedHosts: p.hosts}, nil
}

// fakePipelineProvider serves a fakePipeline per pipeline name, returning the
// per-pipeline host list configured for the test. When allPipelines is set it
// returns that host list for every pipeline name regardless of hostsByPipeline.
type fakePipelineProvider struct {
	hostsByPipeline map[string][]string
	allPipelines    []string
	useAll          bool
}

func (f fakePipelineProvider) GetPipeline(name string) (lib.FilterWeigherPipeline[sched.PlacementRequest], bool) {
	if f.useAll {
		return fakePipeline{hosts: f.allPipelines}, true
	}
	return fakePipeline{hosts: f.hostsByPipeline[name]}, true
}

// fakeGatherer is a no-op gatherer (tests preselect their own hosts).
type fakeGatherer struct{}

func (fakeGatherer) MutateWithAllCandidates(context.Context, *sched.PlacementRequest) error {
	return nil
}

// newMockScheduler builds an in-process compute.Placement whose pipelines return
// the given per-pipeline host lists. Replaces the former httptest mock server.
func newMockScheduler(hostsByPipeline map[string][]string) *sched.Placement {
	return sched.NewPlacement(fakePipelineProvider{hostsByPipeline: hostsByPipeline}, fakeGatherer{})
}

// newMockSchedulerHosts is a convenience for a scheduler that returns the same
// host list regardless of pipeline.
func newMockSchedulerHosts(hosts []string) *sched.Placement {
	return sched.NewPlacement(fakePipelineProvider{allPipelines: hosts, useAll: true}, fakeGatherer{})
}

// fakeErrPipeline models a scheduler run that fails (replaces the former
// HTTP 500 mock server).
type fakeErrPipeline struct{}

func (fakeErrPipeline) Run(sched.PlacementRequest) (sched.PlacementResult, error) {
	return sched.PlacementResult{}, errors.New("boom")
}

type fakeErrPipelineProvider struct{}

func (fakeErrPipelineProvider) GetPipeline(string) (lib.FilterWeigherPipeline[sched.PlacementRequest], bool) {
	return fakeErrPipeline{}, true
}

// newErrScheduler builds a scheduler whose pipeline always returns an error.
func newErrScheduler() *sched.Placement {
	return sched.NewPlacement(fakeErrPipelineProvider{}, fakeGatherer{})
}

// capturePipeline records the request it is run with and returns a fixed host list.
type capturePipeline struct {
	captured *sched.PlacementRequest
	hosts    []string
}

func (p capturePipeline) Run(req sched.PlacementRequest) (sched.PlacementResult, error) {
	*p.captured = req
	return sched.PlacementResult{OrderedHosts: p.hosts}, nil
}

type capturePipelineProvider struct {
	captured *sched.PlacementRequest
	hosts    []string
}

func (f capturePipelineProvider) GetPipeline(string) (lib.FilterWeigherPipeline[sched.PlacementRequest], bool) {
	return capturePipeline(f), true
}

// captureScheduler builds a scheduler that records the request it is run with
// into captured and returns the given hosts.
func captureScheduler(captured *sched.PlacementRequest, hosts []string) *sched.Placement {
	return sched.NewPlacement(capturePipelineProvider{captured: captured, hosts: hosts}, fakeGatherer{})
}

// newController is a test helper that creates a Reconciler with a nil VMSource
// and the given scheduler.
func newController(t *testing.T, c client.Client, cfg Config, scheduler *sched.Placement) *Reconciler {
	t.Helper()
	return NewController(c, cfg, nil, scheduler, nil)
}

// --- unit tests for pure helper functions ---

var (
	dnsLabelRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,61}[a-z0-9]$`)
	hashSuffixRE = regexp.MustCompile(`^[0-9a-f]{6}$`)
)

func TestCrdNameFor(t *testing.T) {
	tests := []struct {
		group, az  string
		wantPrefix string
	}{
		{"hana-v2", "qa-de-1a", "hana-v2-qa-de-1a-"},
		{"My_Group", "eu.west.1", "my-group-eu-west-1-"},
		{"G", "AZ_1", "g-az-1-"},
	}
	for _, tt := range tests {
		got := crdNameFor(tt.group, tt.az)
		// Must be a valid DNS label (lowercase, hyphens, ≤63 chars).
		if len(got) > 63 {
			t.Errorf("crdNameFor(%q, %q) = %q (len=%d > 63)", tt.group, tt.az, got, len(got))
		}
		if !dnsLabelRE.MatchString(got) {
			t.Errorf("crdNameFor(%q, %q) = %q is not a valid DNS label", tt.group, tt.az, got)
		}
		// Must start with the expected sanitised prefix followed by a 6-hex-char hash suffix.
		if len(got) < len(tt.wantPrefix)+6 || got[:len(tt.wantPrefix)] != tt.wantPrefix {
			t.Errorf("crdNameFor(%q, %q) = %q, want prefix %q + 6 hex chars", tt.group, tt.az, got, tt.wantPrefix)
		}
		hashPart := got[len(tt.wantPrefix):]
		if !hashSuffixRE.MatchString(hashPart) {
			t.Errorf("crdNameFor(%q, %q) hash suffix %q is not 6 hex chars", tt.group, tt.az, hashPart)
		}
	}

	// Inputs that differ only by "." vs "-" must produce different CRD names.
	dotName := crdNameFor("hana.v2", "qa-de-1a")
	dashName := crdNameFor("hana-v2", "qa-de-1a")
	if dotName == dashName {
		t.Errorf("crdNameFor collision: hana.v2 and hana-v2 both produced %q", dotName)
	}
}

func TestAvailabilityZones(t *testing.T) {
	hvs := []hv1.Hypervisor{
		*newHypervisor("h1", "az-a", 0),
		*newHypervisor("h2", "az-b", 0),
		*newHypervisor("h3", "az-a", 0),             // duplicate
		{ObjectMeta: metav1.ObjectMeta{Name: "h4"}}, // no label
	}
	got := availabilityZones(hvs)
	want := []string{"az-a", "az-b"}
	if len(got) != len(want) {
		t.Fatalf("availabilityZones() = %v, want %v", got, want)
	}
	sort.Strings(got)
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("availabilityZones()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestCountInstancesInAZ(t *testing.T) {
	// countInstancesInAZ was removed since TotalInstances is no longer stored in the CRD.
	// The AZ instance count is now derived from RunningInstances per flavor group.
	// This test is replaced by the reconcileAZ integration tests which verify RunningInstances.
	t.Skip("countInstancesInAZ removed — see TestReconcileAZ_CreatesCRD")
}

// --- integration-style tests for reconcileAZ ---

func TestReconcileAZ_CreatesCRD(t *testing.T) {
	const (
		groupName = "hana-v2"
		az        = "qa-de-1a"
		memMB     = 4096 // 4 GiB
		memBytes  = int64(memMB) * 1024 * 1024
	)

	scheme := newTestScheme(t)
	hv := newHypervisor("host-1", az, memBytes)
	knowledge := newFlavorGroupKnowledge(t, groupName, memMB)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(knowledge, hv).
		WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}, &v1alpha1.Knowledge{}).
		Build()

	// Both probes return host-1 → total capacity = floor(4GiB/4GiB) = 1, placeable = 1.
	scheduler := newMockSchedulerHosts([]string{"host-1"})

	ctrl := newController(t, fakeClient, Config{
		TotalPipeline:     "kvm-general-purpose-load-balancing",
		PlaceablePipeline: "kvm-general-purpose",
	}, scheduler)

	smallFlavor := compute.FlavorInGroup{Name: groupName + "-small", MemoryMB: memMB, VCPUs: 2}
	groupData := compute.FlavorGroupFeature{
		SmallestFlavor: smallFlavor,
		Flavors:        []compute.FlavorInGroup{smallFlavor},
	}
	hvByName := map[string]hv1.Hypervisor{"host-1": *hv}

	ctrl.reconcileAZ(context.Background(), az,
		map[string]compute.FlavorGroupFeature{groupName: groupData},
		hvByName, map[string]map[string]int64{}, nil, nil, map[vmUsageKey]vmUsage{}, nil)

	var crd v1alpha1.FlavorGroupCapacity
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: crdNameFor(groupName, az)}, &crd); err != nil {
		t.Fatalf("failed to get CRD: %v", err)
	}
	if len(crd.Status.Flavors) != 1 {
		t.Fatalf("len(Status.Flavors) = %d, want 1", len(crd.Status.Flavors))
	}
	f := crd.Status.Flavors[0]
	if f.FlavorName != groupName+"-small" {
		t.Errorf("FlavorName = %q, want %q", f.FlavorName, groupName+"-small")
	}
	if f.TotalCapacityVMSlots != 1 {
		t.Errorf("TotalCapacityVMSlots = %d, want 1", f.TotalCapacityVMSlots)
	}
	if f.TotalCapacityHosts != 1 {
		t.Errorf("TotalCapacityHosts = %d, want 1", f.TotalCapacityHosts)
	}
	if f.PlaceableVMs != 1 {
		t.Errorf("PlaceableVMs = %d, want 1", f.PlaceableVMs)
	}
	if f.PlaceableHosts != 1 {
		t.Errorf("PlaceableHosts = %d, want 1", f.PlaceableHosts)
	}
	// Round-robin assigns the 1 available slot → ExclusivelyFreeCapacity[memory] = 1 flavor slot worth.
	excl := crd.Status.ExclusivelyFreeCapacity[string(v1alpha1.CommittedResourceTypeMemory)]
	if excl.IsZero() {
		t.Errorf("ExclusivelyFreeCapacity[memory] is zero, want non-zero (1 slot assigned)")
	}
	// ExclusivelyRawCapacity[memory] = full EffectiveCapacity of the exclusively assigned host.
	rawCap := crd.Status.ExclusivelyRawCapacity[string(v1alpha1.CommittedResourceTypeMemory)]
	if rawCap.Value() != memBytes {
		t.Errorf("ExclusivelyRawCapacity[memory] = %d, want %d (hv effective capacity)", rawCap.Value(), memBytes)
	}
	// TotalInstances removed; per-group running VMs sourced from VMSource (nil in this test → 0).
	if crd.Status.RunningInstances != 0 {
		t.Errorf("RunningInstances = %d, want 0 (no VMSource configured)", crd.Status.RunningInstances)
	}
}

// TestReconcileAZ_RawCapacityIncludesOccupiedHosts proves that ExclusivelyRawCapacity sums effective
// capacity over ALL eligible hosts, including a fully-occupied host that passes the total
// (empty-datacenter) probe but drops out of the placeable probe. This is the occupied-host dropout
// fix: the raw sum must not lose that host's installed memory.
func TestReconcileAZ_RawCapacityIncludesOccupiedHosts(t *testing.T) {
	const (
		groupName     = "gp-v2"
		az            = "qa-de-1a"
		memMB         = 4096 // 4 GiB flavor
		host1MemByte  = int64(memMB) * 1024 * 1024
		host2MemByte  = 3 * int64(memMB) * 1024 * 1024 // distinct value so we can see host-2 in the sum
		totalPipe     = "kvm-general-purpose-load-balancing"
		placeablePipe = "kvm-general-purpose"
	)

	scheme := newTestScheme(t)
	host1 := newHypervisor("host-1", az, host1MemByte)
	host2 := newHypervisor("host-2", az, host2MemByte)
	knowledge := newFlavorGroupKnowledge(t, groupName, memMB)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(knowledge, host1, host2).
		WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}, &v1alpha1.Knowledge{}).
		Build()

	// Total probe sees both hosts (empty-datacenter); placeable probe sees only host-1 because
	// host-2 is fully occupied and the smallest flavor no longer fits.
	scheduler := newMockScheduler(map[string][]string{
		totalPipe:     {"host-1", "host-2"},
		placeablePipe: {"host-1"},
	})

	ctrl := newController(t, fakeClient, Config{
		TotalPipeline:     totalPipe,
		PlaceablePipeline: placeablePipe,
	}, scheduler)

	smallFlavor := compute.FlavorInGroup{Name: groupName + "-small", MemoryMB: memMB, VCPUs: 2}
	groupData := compute.FlavorGroupFeature{
		SmallestFlavor: smallFlavor,
		Flavors:        []compute.FlavorInGroup{smallFlavor},
	}
	hvByName := map[string]hv1.Hypervisor{"host-1": *host1, "host-2": *host2}

	ctrl.reconcileAZ(context.Background(), az,
		map[string]compute.FlavorGroupFeature{groupName: groupData},
		hvByName, map[string]map[string]int64{}, nil, nil, map[vmUsageKey]vmUsage{}, nil)

	var crd v1alpha1.FlavorGroupCapacity
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: crdNameFor(groupName, az)}, &crd); err != nil {
		t.Fatalf("failed to get CRD: %v", err)
	}
	// Raw must include the occupied host-2, so it equals host-1 + host-2 effective memory.
	rawCap := crd.Status.ExclusivelyRawCapacity[string(v1alpha1.CommittedResourceTypeMemory)]
	if want := host1MemByte + host2MemByte; rawCap.Value() != want {
		t.Errorf("ExclusivelyRawCapacity[memory] = %d, want %d (both eligible hosts incl. occupied host-2)", rawCap.Value(), want)
	}
	// Sanity: the placeable-only free capacity reflects just host-1's single slot, confirming host-2
	// really did drop out of the placeable path.
	if crd.Status.ExclusivelyFreeSlots != 1 {
		t.Errorf("ExclusivelyFreeSlots = %d, want 1 (only host-1 is placeable)", crd.Status.ExclusivelyFreeSlots)
	}
}

func TestReconcileAZ_WritesReservedCapacity(t *testing.T) {
	const (
		groupName  = "hana-v2"
		az         = "qa-de-1a"
		memMB      = 4096 // flavor memory (1 slot)
		flavorMem  = int64(memMB) * 1024 * 1024
		flavorCPUs = 2
	)

	scheme := newTestScheme(t)
	// Host holds 2 flavor slots worth of memory; 1 slot is reserved, 1 remains free.
	hv := newHypervisor("host-1", az, 2*flavorMem)
	knowledge := newFlavorGroupKnowledge(t, groupName, memMB)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(knowledge, hv).
		WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}, &v1alpha1.Knowledge{}).
		Build()

	scheduler := newMockSchedulerHosts([]string{"host-1"})

	ctrl := newController(t, fakeClient, Config{
		TotalPipeline:     "kvm-general-purpose-load-balancing",
		PlaceablePipeline: "kvm-general-purpose",
	}, scheduler)

	smallFlavor := compute.FlavorInGroup{Name: groupName + "-small", MemoryMB: memMB, VCPUs: flavorCPUs}
	groupData := compute.FlavorGroupFeature{SmallestFlavor: smallFlavor, Flavors: []compute.FlavorInGroup{smallFlavor}}
	hvByName := map[string]hv1.Hypervisor{"host-1": *hv}

	// One flavor slot is committed-reserved for this (group, AZ) — attributed upstream by
	// reservedResourcesByGroupAZ and passed in here; reconcileAZ must persist it to the CRD.
	committedByGroupAZ := map[vmUsageKey]map[string]int64{
		{group: groupName, az: az}: {ResourceMemory: flavorMem, ResourceCores: flavorCPUs},
	}

	ctrl.reconcileAZ(context.Background(), az,
		map[string]compute.FlavorGroupFeature{groupName: groupData},
		hvByName, map[string]map[string]int64{}, committedByGroupAZ,
		map[vmUsageKey]map[string]int64{}, map[vmUsageKey]vmUsage{}, nil)

	var crd v1alpha1.FlavorGroupCapacity
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: crdNameFor(groupName, az)}, &crd); err != nil {
		t.Fatalf("failed to get CRD: %v", err)
	}
	reservedMem := crd.Status.ExclusivelyCommittedReservedCapacity[string(v1alpha1.CommittedResourceTypeMemory)]
	if reservedMem.Value() != flavorMem {
		t.Errorf("ExclusivelyCommittedReservedCapacity[memory] = %d, want %d", reservedMem.Value(), flavorMem)
	}
	reservedCores := crd.Status.ExclusivelyCommittedReservedCapacity[string(v1alpha1.CommittedResourceTypeCores)]
	if reservedCores.Value() != flavorCPUs {
		t.Errorf("ExclusivelyCommittedReservedCapacity[cores] = %d, want %d", reservedCores.Value(), flavorCPUs)
	}
	if crd.Status.ExclusivelyCommittedReservedSlots != 1 {
		t.Errorf("ExclusivelyCommittedReservedSlots = %d, want 1", crd.Status.ExclusivelyCommittedReservedSlots)
	}
}

// TestReservedResourcesByGroupAZ verifies reservations are attributed by their own ResourceGroup
// (independent of the split) into two disjoint buckets by type: a host fully packed by empty
// reservations still counts, a shared host splits across two groups, committed and failover land in
// separate buckets, failover ResourceGroup may hold a flavor name, and pending/in-flight
// reservations are skipped.
func TestReservedResourcesByGroupAZ(t *testing.T) {
	const az = "qa-de-1a"
	const flavorMem = int64(4096) * 1024 * 1024
	const flavorCPUs = 2

	scheme := newTestScheme(t)
	// host-1 is shared by group-a and group-b reservations; host-2 is fully packed by a single
	// failover reservation (zero free slots — it would drop out of the split's exclusiveHosts).
	hv1a := newHypervisor("host-1", az, 2*flavorMem)
	hv2 := newHypervisor("host-2", az, flavorMem)

	resources := map[hv1.ResourceName]resource.Quantity{
		hv1.ResourceMemory: *resource.NewQuantity(flavorMem, resource.BinarySI),
		hv1.ResourceCPU:    *resource.NewQuantity(flavorCPUs, resource.DecimalSI),
	}

	// committed reservation on host-1 → group-a (carries the group directly).
	committedA := &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{Name: "committed-a"},
		Spec: v1alpha1.ReservationSpec{
			Type:                         v1alpha1.ReservationTypeCommittedResource,
			AvailabilityZone:             az,
			TargetHost:                   "host-1",
			Resources:                    resources,
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{ResourceGroup: "group-a"},
		},
		Status: v1alpha1.ReservationStatus{Host: "host-1"},
	}
	// failover reservation on the same host-1 → group-b (carries the group name).
	failoverB := &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{Name: "failover-b"},
		Spec: v1alpha1.ReservationSpec{
			Type:                v1alpha1.ReservationTypeFailover,
			AvailabilityZone:    az,
			TargetHost:          "host-1",
			Resources:           resources,
			FailoverReservation: &v1alpha1.FailoverReservationSpec{ResourceGroup: "group-b"},
		},
		Status: v1alpha1.ReservationStatus{Host: "host-1"},
	}
	// failover reservation on the fully-packed host-2 → group-a, resolved from the flavor NAME.
	failoverAByFlavor := &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{Name: "failover-a-flavor"},
		Spec: v1alpha1.ReservationSpec{
			Type:                v1alpha1.ReservationTypeFailover,
			AvailabilityZone:    az,
			TargetHost:          "host-2",
			Resources:           resources,
			FailoverReservation: &v1alpha1.FailoverReservationSpec{ResourceGroup: "group-a-small"},
		},
		Status: v1alpha1.ReservationStatus{Host: "host-2"},
	}
	// pending reservation (no placed host) → skipped, reported on a later cycle.
	pending := &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{Name: "pending"},
		Spec: v1alpha1.ReservationSpec{
			Type:                         v1alpha1.ReservationTypeCommittedResource,
			AvailabilityZone:             az,
			Resources:                    resources,
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{ResourceGroup: "group-a"},
		},
	}
	// in-flight reservation → skipped (counted as running, not reserved).
	inflight := &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{Name: "inflight"},
		Spec: v1alpha1.ReservationSpec{
			Type:             v1alpha1.ReservationTypeInFlight,
			AvailabilityZone: az,
			TargetHost:       "host-1",
			Resources:        resources,
		},
		Status: v1alpha1.ReservationStatus{Host: "host-1"},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(committedA, failoverB, failoverAByFlavor, pending, inflight).
		Build()

	c := newController(t, fakeClient, Config{}, newMockSchedulerHosts(nil))

	flavorA := compute.FlavorInGroup{Name: "group-a-small", MemoryMB: 4096, VCPUs: flavorCPUs}
	flavorB := compute.FlavorInGroup{Name: "group-b-small", MemoryMB: 4096, VCPUs: flavorCPUs}
	flavorGroups := map[string]compute.FlavorGroupFeature{
		"group-a": {Name: "group-a", SmallestFlavor: flavorA, Flavors: []compute.FlavorInGroup{flavorA}},
		"group-b": {Name: "group-b", SmallestFlavor: flavorB, Flavors: []compute.FlavorInGroup{flavorB}},
	}
	hvByName := map[string]hv1.Hypervisor{"host-1": *hv1a, "host-2": *hv2}

	committed, failover, err := c.reservedResourcesByGroupAZ(context.Background(), flavorGroups, hvByName)
	if err != nil {
		t.Fatalf("reservedResourcesByGroupAZ failed: %v", err)
	}

	// group-a committed: the committed reservation on host-1 = 1 slot.
	ac := committed[vmUsageKey{group: "group-a", az: az}]
	if ac[ResourceMemory] != flavorMem || ac[ResourceCores] != flavorCPUs {
		t.Errorf("group-a committed = {mem %d, cores %d}, want {%d, %d}", ac[ResourceMemory], ac[ResourceCores], flavorMem, flavorCPUs)
	}
	// group-a failover: the flavor-name-resolved failover on fully-packed host-2 = 1 slot.
	af := failover[vmUsageKey{group: "group-a", az: az}]
	if af[ResourceMemory] != flavorMem || af[ResourceCores] != flavorCPUs {
		t.Errorf("group-a failover = {mem %d, cores %d}, want {%d, %d}", af[ResourceMemory], af[ResourceCores], flavorMem, flavorCPUs)
	}
	// group-b: single failover on the shared host-1, no committed.
	bf := failover[vmUsageKey{group: "group-b", az: az}]
	if bf[ResourceMemory] != flavorMem || bf[ResourceCores] != flavorCPUs {
		t.Errorf("group-b failover = {mem %d, cores %d}, want {%d, %d}", bf[ResourceMemory], bf[ResourceCores], flavorMem, flavorCPUs)
	}
	if _, ok := committed[vmUsageKey{group: "group-b", az: az}]; ok {
		t.Error("group-b should have no committed reserved capacity")
	}
}

func TestReconcileAZ_SkipsCRDWriteOnSchedulerError(t *testing.T) {
	const (
		groupName = "hana-v2"
		az        = "qa-de-1a"
		memMB     = 2048
	)

	scheme := newTestScheme(t)
	knowledge := newFlavorGroupKnowledge(t, groupName, memMB)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(knowledge).
		WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}, &v1alpha1.Knowledge{}).
		Build()

	// Scheduler returns an error to simulate a failed probe.
	ctrl := newController(t, fakeClient, Config{
		TotalPipeline:     "kvm-general-purpose-load-balancing",
		PlaceablePipeline: "kvm-general-purpose",
	}, newErrScheduler())

	smallFlavor := compute.FlavorInGroup{Name: groupName + "-small", MemoryMB: memMB, VCPUs: 2}
	groupData := compute.FlavorGroupFeature{
		SmallestFlavor: smallFlavor,
		Flavors:        []compute.FlavorInGroup{smallFlavor},
	}

	ctrl.reconcileAZ(context.Background(), az,
		map[string]compute.FlavorGroupFeature{groupName: groupData},
		map[string]hv1.Hypervisor{}, map[string]map[string]int64{}, nil, nil, map[vmUsageKey]vmUsage{}, nil)

	// Stale probes → CRD must NOT be written; last good state is preserved.
	var list v1alpha1.FlavorGroupCapacityList
	if err := fakeClient.List(context.Background(), &list); err != nil {
		t.Fatalf("failed to list CRDs: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("expected 0 CRDs (stale cycle skips write), got %d", len(list.Items))
	}
}

func TestReconcileAZ_MarksExistingCRDNotReadyOnSchedulerError(t *testing.T) {
	const (
		groupName = "hana-v2"
		az        = "qa-de-1a"
		memMB     = 2048
		memBytes  = int64(memMB) * 1024 * 1024
	)

	scheme := newTestScheme(t)
	knowledge := newFlavorGroupKnowledge(t, groupName, memMB)
	crdName := crdNameFor(groupName, az)

	// Pre-create a CRD that was previously Ready=True.
	existing := &v1alpha1.FlavorGroupCapacity{
		ObjectMeta: metav1.ObjectMeta{Name: crdName},
		Spec: v1alpha1.FlavorGroupCapacitySpec{
			FlavorGroup:      groupName,
			AvailabilityZone: az,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(knowledge, existing).
		WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}, &v1alpha1.Knowledge{}).
		Build()

	// Set Ready=True on the pre-existing CRD.
	patch := client.MergeFrom(existing.DeepCopy())
	existing.Status.Conditions = []metav1.Condition{{
		Type:   v1alpha1.FlavorGroupCapacityConditionReady,
		Status: metav1.ConditionTrue,
		Reason: "ReconcileSucceeded",
	}}
	if err := fakeClient.Status().Patch(context.Background(), existing, patch); err != nil {
		t.Fatalf("failed to set Ready=True: %v", err)
	}

	// Scheduler returns an error to simulate a failed probe.
	ctrl := newController(t, fakeClient, Config{
		TotalPipeline:     "kvm-general-purpose-load-balancing",
		PlaceablePipeline: "kvm-general-purpose",
	}, newErrScheduler())

	smallFlavor := compute.FlavorInGroup{Name: groupName + "-small", MemoryMB: memMB, VCPUs: 2}
	groupData := compute.FlavorGroupFeature{
		SmallestFlavor: smallFlavor,
		Flavors:        []compute.FlavorInGroup{smallFlavor},
	}
	hv := newHypervisor("host-1", az, memBytes)
	hvByName := map[string]hv1.Hypervisor{"host-1": *hv}

	ctrl.reconcileAZ(context.Background(), az,
		map[string]compute.FlavorGroupFeature{groupName: groupData},
		hvByName, map[string]map[string]int64{}, nil, nil, map[vmUsageKey]vmUsage{}, nil)

	var crd v1alpha1.FlavorGroupCapacity
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: crdName}, &crd); err != nil {
		t.Fatalf("failed to get CRD: %v", err)
	}

	// CRD must now have Ready=False.
	var readyStatus metav1.ConditionStatus
	for _, c := range crd.Status.Conditions {
		if c.Type == v1alpha1.FlavorGroupCapacityConditionReady {
			readyStatus = c.Status
		}
	}
	if readyStatus != metav1.ConditionFalse {
		t.Errorf("Ready condition = %q, want False after scheduler error", readyStatus)
	}
}

func TestReconcileAZ_IdempotentUpdate(t *testing.T) {
	const (
		groupName = "hana-v2"
		az        = "qa-de-1a"
		memMB     = 2048
		memBytes  = int64(memMB) * 1024 * 1024
	)

	scheme := newTestScheme(t)
	hv := newHypervisor("host-1", az, memBytes)
	knowledge := newFlavorGroupKnowledge(t, groupName, memMB)
	crdName := crdNameFor(groupName, az)

	// Pre-create the CRD to test the update path (not create path).
	existing := &v1alpha1.FlavorGroupCapacity{
		ObjectMeta: metav1.ObjectMeta{Name: crdName},
		Spec: v1alpha1.FlavorGroupCapacitySpec{
			FlavorGroup:      groupName,
			AvailabilityZone: az,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(knowledge, hv, existing).
		WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}, &v1alpha1.Knowledge{}).
		Build()

	scheduler := newMockSchedulerHosts([]string{"host-1"})

	ctrl := newController(t, fakeClient, Config{
		TotalPipeline:     "kvm-general-purpose-load-balancing",
		PlaceablePipeline: "kvm-general-purpose",
	}, scheduler)

	smallFlavor := compute.FlavorInGroup{Name: groupName + "-small", MemoryMB: memMB, VCPUs: 2}
	groupData := compute.FlavorGroupFeature{
		SmallestFlavor: smallFlavor,
		Flavors:        []compute.FlavorInGroup{smallFlavor},
	}
	hvByName := map[string]hv1.Hypervisor{"host-1": *hv}
	groups := map[string]compute.FlavorGroupFeature{groupName: groupData}

	// First call
	ctrl.reconcileAZ(context.Background(), az, groups, hvByName, map[string]map[string]int64{}, nil, nil, map[vmUsageKey]vmUsage{}, nil)
	// Second call — should not error on the already-existing CRD.
	ctrl.reconcileAZ(context.Background(), az, groups, hvByName, map[string]map[string]int64{}, nil, nil, map[vmUsageKey]vmUsage{}, nil)

	var crd v1alpha1.FlavorGroupCapacity
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: crdName}, &crd); err != nil {
		t.Fatalf("failed to get CRD: %v", err)
	}
	if len(crd.Status.Flavors) != 1 {
		t.Fatalf("len(Status.Flavors) = %d, want 1", len(crd.Status.Flavors))
	}
	if crd.Status.Flavors[0].TotalCapacityVMSlots != 1 {
		t.Errorf("TotalCapacityVMSlots = %d, want 1", crd.Status.Flavors[0].TotalCapacityVMSlots)
	}
}

func TestReconcileAll_SkipsGroupsWithNoAZs(t *testing.T) {
	scheme := newTestScheme(t)
	knowledge := newFlavorGroupKnowledge(t, "hana-v2", 2048)

	// No hypervisors → no AZs → reconcileAll returns without error.
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(knowledge).
		WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}, &v1alpha1.Knowledge{}).
		Build()

	ctrl := newController(t, fakeClient, Config{
		TotalPipeline:     "kvm-general-purpose-load-balancing",
		PlaceablePipeline: "kvm-general-purpose",
	}, newMockSchedulerHosts(nil)) // scheduler not called (no AZs)

	if err := ctrl.reconcileAll(context.Background()); err != nil {
		t.Errorf("reconcileAll with no hypervisors returned error: %v", err)
	}

	var list v1alpha1.FlavorGroupCapacityList
	if err := fakeClient.List(context.Background(), &list); err != nil {
		t.Fatalf("failed to list CRDs: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("expected 0 CRDs, got %d", len(list.Items))
	}
}

func TestProbeScheduler_CapacityCalculation(t *testing.T) {
	const memMB = 4096
	const memBytes = int64(memMB) * 1024 * 1024

	scheme := newTestScheme(t)
	hv1Obj := newHypervisor("host-1", "az-a", memBytes)
	hv2Obj := newHypervisor("host-2", "az-a", memBytes*2) // 2x memory

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	// Scheduler returns both hosts.
	scheduler := newMockSchedulerHosts([]string{"host-1", "host-2"})

	c := newController(t, fakeClient, Config{}, scheduler)
	hvByName := map[string]hv1.Hypervisor{
		"host-1": *hv1Obj,
		"host-2": *hv2Obj,
	}
	flavor := compute.FlavorInGroup{Name: "test-flavor", MemoryMB: memMB}

	capacity, hosts, candidates, _, err := c.probeScheduler(context.Background(), flavor, "az-a", "test-pipeline", hvByName, true, nil)
	if err != nil {
		t.Fatalf("probeScheduler failed: %v", err)
	}
	if hosts != 2 {
		t.Errorf("hosts = %d, want 2", hosts)
	}
	// host-1 = 1 slot (4GiB/4GiB), host-2 = 2 slots (8GiB/4GiB).
	if capacity != 3 {
		t.Errorf("capacity = %d, want 3", capacity)
	}
	// Both hosts should appear in the candidate list.
	candidateSet := make(map[string]struct{}, len(candidates))
	for _, h := range candidates {
		candidateSet[h] = struct{}{}
	}
	if _, ok := candidateSet["host-1"]; !ok {
		t.Errorf("host-1 missing from candidates %v", candidates)
	}
	if _, ok := candidateSet["host-2"]; !ok {
		t.Errorf("host-2 missing from candidates %v", candidates)
	}
}

// TestProbeScheduler_SubtractsAllocationsWhenNotIgnored verifies that placeable-probe slot
// counting uses remaining capacity (effectiveCapacity − allocation) while the total-probe uses
// raw capacity.
func TestProbeScheduler_SubtractsAllocationsWhenNotIgnored(t *testing.T) {
	const memMB = 4096
	const memBytes = int64(memMB) * 1024 * 1024

	scheme := newTestScheme(t)

	// Host has 2-slot capacity (2 × flavor), with 1 slot already used by a running VM.
	hv := newHypervisor("host-1", "az-a", memBytes*2)
	hv.Status.Allocation = map[hv1.ResourceName]resource.Quantity{
		hv1.ResourceMemory: *resource.NewQuantity(memBytes, resource.BinarySI),
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	scheduler := newMockSchedulerHosts([]string{"host-1"})

	c := newController(t, fakeClient, Config{}, scheduler)
	hvByName := map[string]hv1.Hypervisor{"host-1": *hv}
	flavor := compute.FlavorInGroup{Name: "test-flavor", MemoryMB: memMB}

	// Total probe (assumeEmptyHosts=true): raw capacity → 2 slots.
	totalCap, _, _, _, err := c.probeScheduler(context.Background(), flavor, "az-a", "total-pipeline", hvByName, true, nil)
	if err != nil {
		t.Fatalf("probeScheduler (total) failed: %v", err)
	}
	if totalCap != 2 {
		t.Errorf("total capacity = %d, want 2 (raw slots)", totalCap)
	}

	// Placeable probe (assumeEmptyHosts=false): capacity − allocation → 1 slot.
	placeableCap, _, _, _, err := c.probeScheduler(context.Background(), flavor, "az-a", "placeable-pipeline", hvByName, false, nil)
	if err != nil {
		t.Fatalf("probeScheduler (placeable) failed: %v", err)
	}
	if placeableCap != 1 {
		t.Errorf("placeable capacity = %d, want 1 (remaining slot after running VM)", placeableCap)
	}
}

func TestReconcileAll_MultipleGroupsAndAZs(t *testing.T) {
	scheme := newTestScheme(t)

	const memMB = 2048
	const memBytes = int64(memMB) * 1024 * 1024

	// Two AZs, two hypervisors.
	hv1Obj := newHypervisor("h1", "az-a", memBytes)
	hv2Obj := newHypervisor("h2", "az-b", memBytes)
	knowledge := newFlavorGroupKnowledge(t, "2152", memMB)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(knowledge, hv1Obj, hv2Obj).
		WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}, &v1alpha1.Knowledge{}).
		Build()

	scheduler := newMockSchedulerHosts([]string{})

	c := newController(t, fakeClient, Config{
		TotalPipeline:     "kvm-general-purpose-load-balancing",
		PlaceablePipeline: "kvm-general-purpose",
	}, scheduler)

	if err := c.reconcileAll(context.Background()); err != nil {
		t.Fatalf("reconcileAll failed: %v", err)
	}

	// Expect one CRD per AZ for the single group.
	var list v1alpha1.FlavorGroupCapacityList
	if err := fakeClient.List(context.Background(), &list); err != nil {
		t.Fatalf("failed to list CRDs: %v", err)
	}
	if len(list.Items) != 2 {
		names := make([]string, len(list.Items))
		for i, item := range list.Items {
			names[i] = item.Name
		}
		t.Errorf("expected 2 CRDs (one per AZ), got %d: %v", len(list.Items), names)
	}
}

func TestReconcileAll_FlavorGroupsKnowledgeNotReady(t *testing.T) {
	scheme := newTestScheme(t)

	// Knowledge CRD exists but is not Ready.
	knowledge := &v1alpha1.Knowledge{
		ObjectMeta: metav1.ObjectMeta{Name: "flavor-groups"},
		Spec: v1alpha1.KnowledgeSpec{
			SchedulingDomain: v1alpha1.SchedulingDomainNova,
			Extractor:        v1alpha1.KnowledgeExtractorSpec{Name: "flavor_groups"},
		},
		Status: v1alpha1.KnowledgeStatus{
			Conditions: []metav1.Condition{
				{
					Type:   v1alpha1.KnowledgeConditionReady,
					Status: metav1.ConditionFalse,
					Reason: "NotReady",
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(knowledge).
		WithStatusSubresource(&v1alpha1.Knowledge{}).
		Build()

	c := newController(t, fakeClient, Config{
		TotalPipeline:     "kvm-general-purpose-load-balancing",
		PlaceablePipeline: "kvm-general-purpose",
	}, newMockSchedulerHosts(nil)) // scheduler not called (knowledge not ready)

	// Should return an error when knowledge is not ready.
	if err := c.reconcileAll(context.Background()); err == nil {
		t.Error("reconcileAll should fail when flavor groups knowledge is not ready")
	}
}

func TestReconcileAZ_ZeroMemoryFlavorSkipped(t *testing.T) {
	scheme := newTestScheme(t)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}).
		Build()
	c := newController(t, fakeClient, Config{}, newMockSchedulerHosts(nil))

	groupData := compute.FlavorGroupFeature{
		SmallestFlavor: compute.FlavorInGroup{Name: "bad-flavor", MemoryMB: 0},
	}
	// reconcileAZ logs and skips groups with zero memory; it does not return an error.
	c.reconcileAZ(context.Background(), "az-a",
		map[string]compute.FlavorGroupFeature{"hana-v2": groupData},
		nil, nil, nil, nil, nil, nil)

	// No CRD should have been created.
	var list v1alpha1.FlavorGroupCapacityList
	if err := fakeClient.List(context.Background(), &list); err != nil {
		t.Fatalf("failed to list CRDs: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("expected 0 CRDs, got %d", len(list.Items))
	}
}

func TestFlavorSlots(t *testing.T) {
	const (
		mem4GiB  = 4 * 1024 * 1024 * 1024
		mem8GiB  = 8 * 1024 * 1024 * 1024
		mem32GiB = 32 * 1024 * 1024 * 1024
	)
	tests := []struct {
		name           string
		memRemaining   int64
		coresRemaining int64
		flavorMem      int64
		flavorCPUs     int64
		want           int64
	}{
		{
			name: "memory is binding constraint",
			// 8 GiB available, flavor needs 4 GiB and 2 cores; 64 cores available → 2 mem-slots, 32 cpu-slots
			memRemaining: mem8GiB, coresRemaining: 64, flavorMem: mem4GiB, flavorCPUs: 2, want: 2,
		},
		{
			name: "CPU is binding constraint",
			// 32 GiB available (fits 8 slots), only 3 cores available (fits 1 slot at 2 vcpus)
			memRemaining: mem32GiB, coresRemaining: 3, flavorMem: mem4GiB, flavorCPUs: 2, want: 1,
		},
		{
			name:         "both constraints equal",
			memRemaining: mem8GiB, coresRemaining: 4, flavorMem: mem4GiB, flavorCPUs: 2, want: 2,
		},
		{
			name:         "zero VCPUs — CPU dimension ignored",
			memRemaining: mem8GiB, coresRemaining: 0, flavorMem: mem4GiB, flavorCPUs: 0, want: 2,
		},
		{
			name:         "not enough memory for even one slot",
			memRemaining: mem4GiB - 1, coresRemaining: 64, flavorMem: mem4GiB, flavorCPUs: 2, want: 0,
		},
		{
			name:         "not enough CPU for even one slot",
			memRemaining: mem32GiB, coresRemaining: 1, flavorMem: mem4GiB, flavorCPUs: 2, want: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resources := map[string]int64{
				ResourceMemory: tt.memRemaining,
				ResourceCores:  tt.coresRemaining,
			}
			got := flavorSlots(resources, tt.flavorMem, tt.flavorCPUs)
			if got != tt.want {
				t.Errorf("flavorSlots() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestComputeTotalCapacity(t *testing.T) {
	mb := func(mb int64) int64 { return mb * 1024 * 1024 }
	tests := []struct {
		name         string
		flavors      []v1alpha1.FlavorCapacityStatus
		specs        map[string]compute.FlavorInGroup
		wantMemBytes int64
		wantCPU      int64
	}{
		{
			name: "single flavor",
			flavors: []v1alpha1.FlavorCapacityStatus{
				{FlavorName: "small", TotalCapacityVMSlots: 10},
			},
			specs: map[string]compute.FlavorInGroup{
				"small": {Name: "small", MemoryMB: 4096, VCPUs: 2},
			},
			wantMemBytes: 10 * mb(4096),
			wantCPU:      20,
		},
		{
			name: "picks flavor with most total memory, not most slots",
			// mem: large wins (2×32GiB=64GiB > 10×4GiB=40GiB); CPU: small wins (10×2=20 > 2×8=16)
			flavors: []v1alpha1.FlavorCapacityStatus{
				{FlavorName: "small", TotalCapacityVMSlots: 10},
				{FlavorName: "large", TotalCapacityVMSlots: 2},
			},
			specs: map[string]compute.FlavorInGroup{
				"small": {Name: "small", MemoryMB: 4096, VCPUs: 2},
				"large": {Name: "large", MemoryMB: 32768, VCPUs: 8},
			},
			wantMemBytes: 2 * mb(32768),
			wantCPU:      20,
		},
		{
			name: "zero slots excluded",
			flavors: []v1alpha1.FlavorCapacityStatus{
				{FlavorName: "small", TotalCapacityVMSlots: 0},
				{FlavorName: "large", TotalCapacityVMSlots: 3},
			},
			specs: map[string]compute.FlavorInGroup{
				"small": {Name: "small", MemoryMB: 4096, VCPUs: 2},
				"large": {Name: "large", MemoryMB: 8192, VCPUs: 4},
			},
			wantMemBytes: 3 * mb(8192),
			wantCPU:      12,
		},
		{
			name:         "all zero slots",
			flavors:      []v1alpha1.FlavorCapacityStatus{{FlavorName: "small", TotalCapacityVMSlots: 0}},
			specs:        map[string]compute.FlavorInGroup{"small": {MemoryMB: 4096, VCPUs: 2}},
			wantMemBytes: 0,
			wantCPU:      0,
		},
		{
			name:         "empty input",
			flavors:      nil,
			specs:        map[string]compute.FlavorInGroup{},
			wantMemBytes: 0,
			wantCPU:      0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotMem, gotCPU := computeTotalCapacity(tt.flavors, tt.specs)
			if gotMem != tt.wantMemBytes {
				t.Errorf("maxMemBytes = %d, want %d", gotMem, tt.wantMemBytes)
			}
			if gotCPU != tt.wantCPU {
				t.Errorf("maxCPUCores = %d, want %d", gotCPU, tt.wantCPU)
			}
		})
	}
}

func TestSumCommittedCapacity(t *testing.T) {
	const (
		groupName = "hana-v2"
		az        = "qa-de-1a"
		memMB     = 4096
		memBytes  = int64(memMB) * 1024 * 1024
	)

	newCR := func(name, group, zone string, state v1alpha1.CommitmentStatus, resType v1alpha1.CommittedResourceType, amount string, acceptedAmount string) *v1alpha1.CommittedResource {
		qty := resource.MustParse(amount)
		cr := &v1alpha1.CommittedResource{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.CommittedResourceSpec{
				FlavorGroupName:  group,
				AvailabilityZone: zone,
				State:            state,
				ResourceType:     resType,
				Amount:           qty,
			},
		}
		if acceptedAmount != "" {
			accepted := resource.MustParse(acceptedAmount)
			cr.Status.AcceptedSpec = &v1alpha1.CommittedResourceSpec{
				Amount: accepted,
			}
		}
		return cr
	}

	scheme := newTestScheme(t)
	objects := []client.Object{
		// Should count: confirmed, memory, right group+AZ, AcceptedAmount set.
		newCR("cr1", groupName, az, v1alpha1.CommitmentStatusConfirmed, v1alpha1.CommittedResourceTypeMemory, "8Gi", "8Gi"),
		// Should count: guaranteed, memory, right group+AZ, no AcceptedAmount → falls back to Spec.Amount.
		newCR("cr2", groupName, az, v1alpha1.CommitmentStatusGuaranteed, v1alpha1.CommittedResourceTypeMemory, "4Gi", ""),
		// Should NOT count: wrong state.
		newCR("cr3", groupName, az, v1alpha1.CommitmentStatusPlanned, v1alpha1.CommittedResourceTypeMemory, "4Gi", ""),
		// Should NOT count: wrong resource type.
		newCR("cr4", groupName, az, v1alpha1.CommitmentStatusConfirmed, v1alpha1.CommittedResourceTypeCores, "4Gi", ""),
		// Should NOT count: wrong AZ.
		newCR("cr5", groupName, "other-az", v1alpha1.CommitmentStatusConfirmed, v1alpha1.CommittedResourceTypeMemory, "4Gi", ""),
		// Should NOT count: wrong flavor group.
		newCR("cr6", "other-group", az, v1alpha1.CommitmentStatusConfirmed, v1alpha1.CommittedResourceTypeMemory, "4Gi", ""),
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objects...).
		Build()

	c := newController(t, fakeClient, Config{}, newMockSchedulerHosts(nil))
	// smallestFlavorBytes = 4GiB → cr1 = 8GiB/4GiB = 2 slots, cr2 = 4GiB/4GiB = 1 slot → total = 3.
	got, err := c.sumCommittedCapacity(context.Background(), groupName, az, memBytes)
	if err != nil {
		t.Fatalf("sumCommittedCapacity failed: %v", err)
	}
	if got != 3 {
		t.Errorf("sumCommittedCapacity = %d, want 3", got)
	}
}

// TestProbeScheduler_SubtractsReservationBlocksWhenNotIgnored verifies that placeable-probe
// slot counting subtracts per-host reservation blocks in addition to hv.Status.Allocation.
// mockVMSource is a test implementation of VMSource that returns a fixed list of VMs.
type mockVMSource struct {
	vms []reservations.VM
	err error
}

func (m *mockVMSource) ListVMs(_ context.Context) ([]reservations.VM, error) {
	return m.vms, m.err
}

func (m *mockVMSource) ListVMsByProject(_ context.Context, _ string) ([]reservations.VM, error) {
	return m.vms, m.err
}

func (m *mockVMSource) ListVMsOnHypervisors(_ context.Context, _ *hv1.HypervisorList, _ bool) ([]reservations.VM, error) {
	return m.vms, m.err
}

func (m *mockVMSource) GetVM(_ context.Context, _ string) (*reservations.VM, error) {
	return nil, nil
}

func (m *mockVMSource) IsServerActive(_ context.Context, _ string) (bool, error) {
	return false, nil
}

func (m *mockVMSource) GetDeletedVMInfo(_ context.Context, _ string) (*reservations.DeletedVMInfo, error) {
	return nil, nil
}

// TestComputeVMUsage_ZerosOutWhenAllVMsRemoved verifies that after a successful
// ListVMsOnHypervisors call that returns no VMs for a (flavorGroup, AZ) pair,
// the result map entry has fresh=true with zero instances/resources, ensuring
// RunningInstances and RunningResources are zeroed out in the CRD.
func TestComputeVMUsage_ZerosOutWhenAllVMsRemoved(t *testing.T) {
	const (
		groupName = "hana-v2"
		az        = "qa-de-1a"
		memMB     = 4096
		memBytes  = int64(memMB) * 1024 * 1024
	)

	scheme := newTestScheme(t)
	hv := newHypervisor("host-1", az, memBytes)
	knowledge := newFlavorGroupKnowledge(t, groupName, memMB)

	// Pre-create CRD with non-zero RunningInstances to simulate prior state.
	crdName := crdNameFor(groupName, az)
	existing := &v1alpha1.FlavorGroupCapacity{
		ObjectMeta: metav1.ObjectMeta{Name: crdName},
		Spec: v1alpha1.FlavorGroupCapacitySpec{
			FlavorGroup:      groupName,
			AvailabilityZone: az,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(knowledge, hv, existing).
		WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}, &v1alpha1.Knowledge{}).
		Build()

	// Set RunningInstances to non-zero via a status patch.
	patch := client.MergeFrom(existing.DeepCopy())
	existing.Status.RunningInstances = 5
	existing.Status.RunningResources = map[string]resource.Quantity{
		string(v1alpha1.CommittedResourceTypeMemory): *resource.NewQuantity(memBytes*5, resource.BinarySI),
	}
	if err := fakeClient.Status().Patch(context.Background(), existing, patch); err != nil {
		t.Fatalf("failed to patch CRD status: %v", err)
	}

	// Scheduler returns host-1 so probes succeed.
	scheduler := newMockSchedulerHosts([]string{"host-1"})

	// VMSource returns empty list (all VMs removed).
	vmSource := &mockVMSource{vms: []reservations.VM{}}

	ctrl := NewController(fakeClient, Config{
		TotalPipeline:     "kvm-general-purpose-load-balancing",
		PlaceablePipeline: "kvm-general-purpose",
	}, vmSource, scheduler, nil)

	smallFlavor := compute.FlavorInGroup{Name: groupName + "-small", MemoryMB: memMB, VCPUs: 2}
	groupData := compute.FlavorGroupFeature{
		Name:           groupName,
		SmallestFlavor: smallFlavor,
		Flavors:        []compute.FlavorInGroup{smallFlavor},
	}
	hvByName := map[string]hv1.Hypervisor{"host-1": *hv}
	groups := map[string]compute.FlavorGroupFeature{groupName: groupData}

	// Compute VM usage — should return fresh=true with zero instances.
	usageByKey := ctrl.computeVMUsage(context.Background(), groups, []hv1.Hypervisor{*hv})
	key := vmUsageKey{group: groupName, az: az}
	usage, exists := usageByKey[key]
	if !exists {
		t.Fatalf("expected usage entry for key %v, got none", key)
	}
	if !usage.fresh {
		t.Errorf("usage.fresh = false, want true (successful call with no VMs)")
	}
	if usage.instances != 0 {
		t.Errorf("usage.instances = %d, want 0", usage.instances)
	}

	// Now run reconcileAZ to verify the CRD gets zeroed out.
	ctrl.reconcileAZ(context.Background(), az, groups, hvByName, map[string]map[string]int64{}, nil, nil, usageByKey, nil)

	var crd v1alpha1.FlavorGroupCapacity
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: crdName}, &crd); err != nil {
		t.Fatalf("failed to get CRD: %v", err)
	}
	if crd.Status.RunningInstances != 0 {
		t.Errorf("RunningInstances = %d, want 0 (all VMs removed)", crd.Status.RunningInstances)
	}
	if crd.Status.RunningResources != nil {
		for k, v := range crd.Status.RunningResources {
			if !v.IsZero() {
				t.Errorf("RunningResources[%s] = %s, want 0", k, v.String())
			}
		}
	}
}

func TestProbeScheduler_SubtractsReservationBlocksWhenNotIgnored(t *testing.T) {
	const memMB = 4096
	const memBytes = int64(memMB) * 1024 * 1024

	scheme := newTestScheme(t)

	// Host has 3-slot capacity (3 × flavor), 1 slot used by running VM, 1 slot blocked by reservation.
	hv := newHypervisor("host-1", "az-a", memBytes*3)
	hv.Status.Allocation = map[hv1.ResourceName]resource.Quantity{
		hv1.ResourceMemory: *resource.NewQuantity(memBytes, resource.BinarySI),
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	scheduler := newMockSchedulerHosts([]string{"host-1"})

	c := newController(t, fakeClient, Config{}, scheduler)
	hvByName := map[string]hv1.Hypervisor{"host-1": *hv}
	flavor := compute.FlavorInGroup{Name: "test-flavor", MemoryMB: memMB}

	// Total probe: raw 3 slots, no subtraction.
	totalCap, _, _, _, err := c.probeScheduler(context.Background(), flavor, "az-a", "total-pipeline", hvByName, true, nil)
	if err != nil {
		t.Fatalf("probeScheduler (total) failed: %v", err)
	}
	if totalCap != 3 {
		t.Errorf("total capacity = %d, want 3", totalCap)
	}

	// Placeable probe with 1 reservation block: 3 - 1 (alloc) - 1 (reservation) = 1 slot.
	blockedByReservations := map[string]map[string]int64{
		"host-1": {ResourceMemory: memBytes}, // 1 reservation blocking 1 slot's worth of memory
	}
	placeableCap, _, _, _, err := c.probeScheduler(context.Background(), flavor, "az-a", "placeable-pipeline", hvByName, false, blockedByReservations)
	if err != nil {
		t.Fatalf("probeScheduler (placeable) failed: %v", err)
	}
	if placeableCap != 1 {
		t.Errorf("placeable capacity = %d, want 1 (3 slots − 1 alloc − 1 reservation)", placeableCap)
	}
}

func TestProbeScheduler_SetsCapacityProbeIntent(t *testing.T) {
	scheme := newTestScheme(t)
	hv := newHypervisor("host-1", "az-a", 4096*1024*1024)

	// Capture the request the scheduler receives so we can assert the probe
	// intent and project are set.
	var capturedReq sched.PlacementRequest
	captured := captureScheduler(&capturedReq, []string{"host-1"})

	c := NewController(fake.NewClientBuilder().WithScheme(scheme).Build(), Config{}, nil, captured, nil)
	hvByName := map[string]hv1.Hypervisor{"host-1": *hv}
	flavor := compute.FlavorInGroup{Name: "test-flavor", MemoryMB: 4096}

	if _, _, _, _, err := c.probeScheduler(context.Background(), flavor, "az-a", "test-pipeline", hvByName, true, nil); err != nil {
		t.Fatalf("probeScheduler failed: %v", err)
	}
	if capturedReq.Intent != schedulerapi.CapacityProbeIntent {
		t.Errorf("capacity probe must set Intent=%q, got %q", schedulerapi.CapacityProbeIntent, capturedReq.Intent)
	}
	if capturedReq.ProjectID != "cortex-capacity-probe" {
		t.Errorf("capacity probe must send ProjectID cortex-capacity-probe, got %q", capturedReq.ProjectID)
	}
}

// TestReconcile_ReactsToKnowledgeChange verifies that Reconcile() runs reconcileAll() and
// writes FlavorGroupCapacity CRDs when triggered by a watch event (simulated here by calling
// Reconcile directly with the coalesced key).
func TestReconcile_ReactsToKnowledgeChange(t *testing.T) {
	const (
		groupName = "hana-v2"
		az        = "qa-de-1a"
		memMB     = 4096
		memBytes  = int64(memMB) * 1024 * 1024
	)

	scheme := newTestScheme(t)
	hv := newHypervisor("host-1", az, memBytes)
	knowledge := newFlavorGroupKnowledge(t, groupName, memMB)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(knowledge, hv).
		WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}, &v1alpha1.Knowledge{}).
		Build()

	scheduler := newMockSchedulerHosts([]string{"host-1"})

	r := NewController(fakeClient, Config{
		TotalPipeline:        "kvm-general-purpose-load-balancing",
		PlaceablePipeline:    "kvm-general-purpose",
		ReconcileInterval:    metav1.Duration{Duration: 5 * time.Minute},
		MinReconcileInterval: metav1.Duration{Duration: 30 * time.Second},
	}, nil, scheduler, nil)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: coalescedKey}}
	result, err := r.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}
	if result.RequeueAfter != 5*time.Minute {
		t.Errorf("RequeueAfter = %v, want 5m (periodic floor)", result.RequeueAfter)
	}

	// reconcileAll should have written one CRD for the single (group × AZ) pair.
	var list v1alpha1.FlavorGroupCapacityList
	if err := fakeClient.List(context.Background(), &list); err != nil {
		t.Fatalf("failed to list CRDs: %v", err)
	}
	if len(list.Items) != 1 {
		t.Errorf("expected 1 FlavorGroupCapacity CRD after reactive reconcile, got %d", len(list.Items))
	}
}

// TestReconcile_MinIntervalEarlyReturn verifies that a second Reconcile() call within
// MinReconcileInterval returns early (no reconcileAll) with RequeueAfter set to the
// remaining cooldown duration.
func TestReconcile_MinIntervalEarlyReturn(t *testing.T) {
	const (
		groupName = "hana-v2"
		az        = "qa-de-1a"
		memMB     = 4096
		memBytes  = int64(memMB) * 1024 * 1024
	)

	scheme := newTestScheme(t)
	hv := newHypervisor("host-1", az, memBytes)
	knowledge := newFlavorGroupKnowledge(t, groupName, memMB)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(knowledge, hv).
		WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}, &v1alpha1.Knowledge{}).
		Build()

	scheduler := newMockSchedulerHosts([]string{"host-1"})

	minInterval := 30 * time.Second
	r := NewController(fakeClient, Config{
		TotalPipeline:        "kvm-general-purpose-load-balancing",
		PlaceablePipeline:    "kvm-general-purpose",
		ReconcileInterval:    metav1.Duration{Duration: 5 * time.Minute},
		MinReconcileInterval: metav1.Duration{Duration: minInterval},
	}, nil, scheduler, nil)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: coalescedKey}}

	// First call: should run reconcileAll and succeed.
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("first Reconcile returned error: %v", err)
	}

	// Second call immediately after: should return early without running reconcileAll.
	result, err := r.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("second Reconcile returned error: %v", err)
	}
	if result.RequeueAfter == 0 {
		t.Fatal("second Reconcile: expected non-zero RequeueAfter (min interval early return), got 0")
	}
	if result.RequeueAfter > minInterval {
		t.Errorf("second Reconcile: RequeueAfter %v exceeds MinReconcileInterval %v", result.RequeueAfter, minInterval)
	}

	// Only one CRD should exist — the second call must not have triggered reconcileAll.
	var list v1alpha1.FlavorGroupCapacityList
	if err := fakeClient.List(context.Background(), &list); err != nil {
		t.Fatalf("failed to list CRDs: %v", err)
	}
	if len(list.Items) != 1 {
		t.Errorf("expected 1 CRD (only first reconcile ran), got %d", len(list.Items))
	}
}

// newCRReservation is a test helper that builds a committed-resource Reservation with Status.Host set.
func newCRReservation(name, flavorGroup, host string) *v1alpha1.Reservation {
	return &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				v1alpha1.LabelReservationType: v1alpha1.ReservationTypeLabelCommittedResource,
			},
		},
		Spec: v1alpha1.ReservationSpec{
			Type: v1alpha1.ReservationTypeCommittedResource,
			CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{
				ResourceGroup: flavorGroup,
			},
		},
		Status: v1alpha1.ReservationStatus{Host: host},
	}
}

func TestGcMisplacedReservations(t *testing.T) {
	const az = "qa-de-1a"
	const otherAZ = "qa-de-1b"

	tests := []struct {
		name         string
		results      []probeGroupResult
		hvByName     map[string]hv1.Hypervisor
		reservations []*v1alpha1.Reservation
		wantDeleted  int
		wantKept     []string // reservation names expected to survive
	}{
		{
			name: "deletes slot on host that left the flavor group",
			results: []probeGroupResult{{
				groupName:               "hana-v2",
				allFresh:                true,
				smallestTotalCandidates: []string{"host-1", "host-2"},
			}},
			hvByName: map[string]hv1.Hypervisor{
				"host-1": *newHypervisor("host-1", az, 0),
				"host-2": *newHypervisor("host-2", az, 0),
				"host-3": *newHypervisor("host-3", az, 0),
			},
			reservations: []*v1alpha1.Reservation{
				newCRReservation("slot-valid", "hana-v2", "host-1"),
				newCRReservation("slot-drifted", "hana-v2", "host-3"),
			},
			wantDeleted: 1,
			wantKept:    []string{"slot-valid"},
		},
		{
			name: "skips unplaced slot (Status.Host empty)",
			results: []probeGroupResult{{
				groupName:               "hana-v2",
				allFresh:                true,
				smallestTotalCandidates: []string{"host-1"},
			}},
			hvByName: map[string]hv1.Hypervisor{
				"host-1": *newHypervisor("host-1", az, 0),
			},
			reservations: []*v1alpha1.Reservation{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:   "unplaced",
						Labels: map[string]string{v1alpha1.LabelReservationType: v1alpha1.ReservationTypeLabelCommittedResource},
					},
					Spec: v1alpha1.ReservationSpec{
						Type: v1alpha1.ReservationTypeCommittedResource,
						CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{
							ResourceGroup: "hana-v2",
						},
					},
					// Status.Host intentionally empty
				},
			},
			wantDeleted: 0,
			wantKept:    []string{"unplaced"},
		},
		{
			name: "fails open when probe data is not fresh",
			results: []probeGroupResult{{
				groupName:               "hana-v2",
				allFresh:                false, // probe failed
				smallestTotalCandidates: nil,
			}},
			hvByName: map[string]hv1.Hypervisor{
				"host-bad": *newHypervisor("host-bad", az, 0),
			},
			reservations: []*v1alpha1.Reservation{
				newCRReservation("slot-on-bad-host", "hana-v2", "host-bad"),
			},
			wantDeleted: 0,
			wantKept:    []string{"slot-on-bad-host"},
		},
		{
			name: "skips slots in a different AZ",
			results: []probeGroupResult{{
				groupName:               "hana-v2",
				allFresh:                true,
				smallestTotalCandidates: []string{"host-1"},
			}},
			hvByName: map[string]hv1.Hypervisor{
				"host-1":        *newHypervisor("host-1", az, 0),
				"host-other-az": *newHypervisor("host-other-az", otherAZ, 0),
			},
			reservations: []*v1alpha1.Reservation{
				// This slot is on host-other-az which is not in the allowed set for this AZ.
				// But it belongs to a different AZ, so this reconcile pass must not delete it.
				newCRReservation("slot-other-az", "hana-v2", "host-other-az"),
			},
			wantDeleted: 0,
			wantKept:    []string{"slot-other-az"},
		},
		{
			name: "skips slots for unknown flavor group (not in results)",
			results: []probeGroupResult{{
				groupName:               "hana-v2",
				allFresh:                true,
				smallestTotalCandidates: []string{"host-1"},
			}},
			hvByName: map[string]hv1.Hypervisor{
				"host-1": *newHypervisor("host-1", az, 0),
				"host-2": *newHypervisor("host-2", az, 0),
			},
			reservations: []*v1alpha1.Reservation{
				// This slot is for group "other-group" which is not in results → fail open.
				newCRReservation("slot-unknown-group", "other-group", "host-2"),
			},
			wantDeleted: 0,
			wantKept:    []string{"slot-unknown-group"},
		},
		{
			name: "shared host: slot for group A on host also in group B is kept",
			results: []probeGroupResult{
				{
					groupName:               "group-a",
					allFresh:                true,
					smallestTotalCandidates: []string{"host-1", "host-shared"},
				},
				{
					groupName:               "group-b",
					allFresh:                true,
					smallestTotalCandidates: []string{"host-shared", "host-3"},
				},
			},
			hvByName: map[string]hv1.Hypervisor{
				"host-1":       *newHypervisor("host-1", az, 0),
				"host-shared":  *newHypervisor("host-shared", az, 0),
				"host-3":       *newHypervisor("host-3", az, 0),
				"host-drifted": *newHypervisor("host-drifted", az, 0),
			},
			reservations: []*v1alpha1.Reservation{
				newCRReservation("slot-a-on-shared", "group-a", "host-shared"), // allowed: host-shared is in group-a's set
				newCRReservation("slot-a-drifted", "group-a", "host-drifted"),  // not allowed: host-drifted not in group-a's set
				newCRReservation("slot-b-on-shared", "group-b", "host-shared"), // allowed: host-shared is in group-b's set
			},
			wantDeleted: 1,
			wantKept:    []string{"slot-a-on-shared", "slot-b-on-shared"},
		},
		{
			name:    "no results — returns zero without listing",
			results: []probeGroupResult{},
			hvByName: map[string]hv1.Hypervisor{
				"host-1": *newHypervisor("host-1", az, 0),
			},
			reservations: []*v1alpha1.Reservation{
				newCRReservation("slot-1", "hana-v2", "host-1"),
			},
			wantDeleted: 0,
			wantKept:    []string{"slot-1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			objs := make([]client.Object, 0, len(tc.reservations))
			for _, r := range tc.reservations {
				objs = append(objs, r)
			}
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objs...).
				WithStatusSubresource(&v1alpha1.Reservation{}).
				Build()

			ctrl := newController(t, fakeClient, Config{}, newMockSchedulerHosts(nil))
			items := make([]v1alpha1.Reservation, 0, len(tc.reservations))
			for _, r := range tc.reservations {
				items = append(items, *r)
			}
			deleted := ctrl.gcMisplacedReservations(context.Background(), tc.results, az, tc.hvByName, items, log.WithValues())

			if deleted != tc.wantDeleted {
				t.Errorf("gcMisplacedReservations() deleted %d, want %d", deleted, tc.wantDeleted)
			}

			var remaining v1alpha1.ReservationList
			if err := fakeClient.List(context.Background(), &remaining); err != nil {
				t.Fatalf("failed to list reservations: %v", err)
			}
			survivorNames := make([]string, 0, len(remaining.Items))
			for _, r := range remaining.Items {
				survivorNames = append(survivorNames, r.Name)
			}
			sort.Strings(survivorNames)
			sort.Strings(tc.wantKept)
			if len(survivorNames) != len(tc.wantKept) {
				t.Errorf("remaining reservations = %v, want %v", survivorNames, tc.wantKept)
				return
			}
			for i := range tc.wantKept {
				if survivorNames[i] != tc.wantKept[i] {
					t.Errorf("remaining[%d] = %q, want %q", i, survivorNames[i], tc.wantKept[i])
				}
			}
		})
	}
}
