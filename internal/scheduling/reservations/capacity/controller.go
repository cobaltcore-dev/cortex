// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package capacity

import (
	"context"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"time"

	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	schedulerapi "github.com/cobaltcore-dev/cortex/api/external/nova"
	"github.com/cobaltcore-dev/cortex/api/scheduling"
	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	knowledge "github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	sched "github.com/cobaltcore-dev/cortex/internal/scheduling/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
	capacitypkg "github.com/cobaltcore-dev/cortex/pkg/capacity"
	"github.com/cobaltcore-dev/cortex/pkg/multicluster"
	"github.com/go-logr/logr"
)

var log = ctrl.Log.WithName("capacity-controller").WithValues("module", "capacity")

// coalescedKey is the single reconcile key used for all watch events.
// All CRD changes are coalesced into this one key so rapid changes never
// cause rapid-fire scheduler probes.
const coalescedKey = "capacity"

// flavorGroupsKnowledgePredicate fires only for the "flavor_groups" Knowledge object.
// Other Knowledge objects (different extractors) are irrelevant to capacity.
var flavorGroupsKnowledgePredicate = predicate.NewPredicateFuncs(func(obj client.Object) bool {
	k, ok := obj.(*v1alpha1.Knowledge)
	if !ok {
		return false
	}
	return k.Spec.Extractor.Name == "flavor_groups"
})

// hvCapacityChangePredicate fires only when Allocation, EffectiveCapacity, or Capacity
// changed on a Hypervisor, and only for hypervisors that carry an AZ label.
// Label/annotation-only updates and unrelated status field changes are ignored.
var hvCapacityChangePredicate = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool {
		_, hasAZ := e.Object.GetLabels()["topology.kubernetes.io/zone"]
		return hasAZ
	},
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldAZ := e.ObjectOld.GetLabels()["topology.kubernetes.io/zone"]
		newAZ := e.ObjectNew.GetLabels()["topology.kubernetes.io/zone"]
		if newAZ == "" {
			return false
		}
		if oldAZ != newAZ {
			return true
		}
		oldHV, ok1 := e.ObjectOld.(*hv1.Hypervisor)
		newHV, ok2 := e.ObjectNew.(*hv1.Hypervisor)
		if !ok1 || !ok2 {
			return false
		}
		return !capacityMapsEqual(oldHV.Status.Allocation, newHV.Status.Allocation) ||
			!capacityMapsEqual(oldHV.Status.EffectiveCapacity, newHV.Status.EffectiveCapacity) ||
			!capacityMapsEqual(oldHV.Status.Capacity, newHV.Status.Capacity)
	},
	DeleteFunc: func(e event.DeleteEvent) bool {
		_, hasAZ := e.Object.GetLabels()["topology.kubernetes.io/zone"]
		return hasAZ
	},
	GenericFunc: func(e event.GenericEvent) bool { return false },
}

// capacityMapsEqual returns true if two resource maps are equal by value.
func capacityMapsEqual(a, b map[hv1.ResourceName]resource.Quantity) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va.Cmp(vb) != 0 {
			return false
		}
	}
	return true
}

// Reconciler reconciles FlavorGroupCapacity CRDs, driven by both watch events and a
// periodic floor timer. All watch events are coalesced into a single reconcile key so
// rapid changes produce at most one queued reconcile.
type Reconciler struct {
	client    client.Client
	vmSource  reservations.VMSource
	scheduler *sched.Placement
	config    Config
	monitor   *Monitor

	lastReconcileAt time.Time
}

func NewController(c client.Client, config Config, vmSource reservations.VMSource, scheduler *sched.Placement, monitor *Monitor) *Reconciler {
	return &Reconciler{
		client:    c,
		vmSource:  vmSource,
		scheduler: scheduler,
		config:    config,
		monitor:   monitor,
	}
}

// Reconcile implements reconcile.Reconciler. It is called by controller-runtime whenever a
// watched CRD changes, and also on the periodic RequeueAfter floor set by ReconcileInterval.
// If called sooner than MinReconcileInterval since the last successful run, it returns early.
func (c *Reconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	elapsed := time.Since(c.lastReconcileAt)
	minInterval := c.config.MinReconcileInterval.Duration

	if !c.lastReconcileAt.IsZero() && elapsed < minInterval {
		remaining := minInterval - elapsed
		LoggerFromContext(ctx).V(1).Info("skipping reconcile: min interval not elapsed",
			"elapsed", elapsed.Round(time.Second),
			"remaining", remaining.Round(time.Second))
		return ctrl.Result{RequeueAfter: remaining}, nil
	}

	cycleCtx := WithNewGlobalRequestID(ctx)
	if err := c.reconcileAll(cycleCtx); err != nil {
		LoggerFromContext(cycleCtx).Error(err, "reconcile cycle failed")
		return ctrl.Result{}, err
	}

	c.lastReconcileAt = time.Now()

	return ctrl.Result{RequeueAfter: c.config.ReconcileInterval.Duration}, nil
}

// SetupWithManager registers the reconciler with the controller manager and sets up watches
// on all CRDs that affect capacity output. All events are coalesced to a single key.
func (c *Reconciler) SetupWithManager(mgr ctrl.Manager, mcl *multicluster.Client) error {
	log.Info("starting capacity reconciler",
		"reconcileInterval", c.config.ReconcileInterval.Duration,
		"minReconcileInterval", c.config.MinReconcileInterval.Duration)

	coalesce := func(_ context.Context, _ client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: coalescedKey}}}
	}

	bldr := multicluster.BuildController(mcl, mgr)
	var err error

	bldr, err = bldr.WatchesMulticluster(&v1alpha1.Knowledge{}, handler.EnqueueRequestsFromMapFunc(coalesce), flavorGroupsKnowledgePredicate)
	if err != nil {
		return fmt.Errorf("failed to watch Knowledge: %w", err)
	}
	bldr, err = bldr.WatchesMulticluster(&hv1.Hypervisor{}, handler.EnqueueRequestsFromMapFunc(coalesce), hvCapacityChangePredicate)
	if err != nil {
		return fmt.Errorf("failed to watch Hypervisor: %w", err)
	}
	bldr, err = bldr.WatchesMulticluster(&v1alpha1.Reservation{}, handler.EnqueueRequestsFromMapFunc(coalesce))
	if err != nil {
		return fmt.Errorf("failed to watch Reservation: %w", err)
	}
	bldr, err = bldr.WatchesMulticluster(&v1alpha1.Pipeline{}, handler.EnqueueRequestsFromMapFunc(coalesce))
	if err != nil {
		return fmt.Errorf("failed to watch Pipeline: %w", err)
	}

	return bldr.Named("capacity").
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(c)
}

type vmUsageKey struct{ group, az string }

// vmUsage aggregates resource totals for running VMs in one (group × AZ).
// resources keys are ResourceMemory (bytes) and ResourceCores (count).
// fresh is false when the VMSource call failed — running fields must not be overwritten.
type vmUsage struct {
	instances int64
	resources map[string]int64
	fresh     bool
}

// probeGroupResult holds the outcome of probing all flavors in one (group × AZ).
type probeGroupResult struct {
	groupName string
	groupData knowledge.FlavorGroupFeature
	flavors   []v1alpha1.FlavorCapacityStatus
	// allFresh is false if any scheduler probe failed; the group's CRD is left unchanged.
	allFresh           bool
	smallestCandidates []string
	// smallestTotalCandidates are the smallest flavor's empty-datacenter candidates: every host
	// eligible for the group in this AZ, including fully occupied ones. Used for InstalledRawCapacity
	// and GC drift detection.
	smallestTotalCandidates []string
	committedCapacity       int64
}

// flavorSlots returns the number of VM slots a resource map can fit for the given flavor.
// It is the binding constraint across both memory and CPU: min(memSlots, cpuSlots).
func flavorSlots(resources map[string]int64, flavorMemBytes, flavorVCPUs int64) int64 {
	slots := resources[ResourceMemory] / flavorMemBytes
	if flavorVCPUs > 0 {
		if cpuSlots := resources[ResourceCores] / flavorVCPUs; cpuSlots < slots {
			slots = cpuSlots
		}
	}
	return slots
}

// reconcileAll iterates all AZs, runs the round-robin split per AZ, then writes CRDs.
func (c *Reconciler) reconcileAll(ctx context.Context) error {
	logger := LoggerFromContext(ctx)
	startTime := time.Now()

	flavorGroups, err := knowledge.GetAllFlavorGroups(ctx, c.client, nil)
	if err != nil {
		return fmt.Errorf("failed to get flavor groups: %w", err)
	}

	var hvList hv1.HypervisorList
	if err := c.client.List(ctx, &hvList); err != nil {
		return fmt.Errorf("failed to list hypervisors: %w", err)
	}

	hvByName := make(map[string]hv1.Hypervisor, len(hvList.Items))
	for _, hv := range hvList.Items {
		hvByName[hv.Name] = hv
	}

	azs := availabilityZones(hvList.Items)

	blockedByReservations, err := c.blockedResourcesByHost(ctx)
	if err != nil {
		logger.Error(err, "failed to compute blocked resources by host, placeable slot counts may be overstated")
		blockedByReservations = map[string]map[string]int64{}
	}

	committedByGroupAZ, failoverByGroupAZ, err := c.reservedResourcesByGroupAZ(ctx, flavorGroups, hvByName)
	if err != nil {
		logger.Error(err, "failed to attribute reserved capacity to flavor groups, reserved capacity will be omitted")
		committedByGroupAZ = map[vmUsageKey]map[string]int64{}
		failoverByGroupAZ = map[vmUsageKey]map[string]int64{}
	}

	usageByKey := c.computeVMUsage(ctx, flavorGroups, hvList.Items)

	var crReservations []v1alpha1.Reservation
	var crResList v1alpha1.ReservationList
	if err := c.client.List(ctx, &crResList, client.MatchingLabels{
		v1alpha1.LabelReservationType: v1alpha1.ReservationTypeLabelCommittedResource,
	}); err != nil {
		logger.Error(err, "failed to list committed-resource reservations, GC drift detection will be skipped this cycle")
	} else {
		crReservations = crResList.Items
	}

	for _, az := range azs {
		c.reconcileAZ(ctx, az, flavorGroups, hvByName, blockedByReservations, committedByGroupAZ, failoverByGroupAZ, usageByKey, crReservations)
	}

	logger.Info("capacity reconcile cycle completed",
		"flavorGroups", len(flavorGroups),
		"availabilityZones", len(azs),
		"hypervisors", len(hvList.Items),
		"duration", time.Since(startTime).String())
	return nil
}

// computeVMUsage fetches running VMs and aggregates usage per (flavorGroup, az).
// On error returns an empty map with fresh=false — callers must not overwrite running fields.
func (c *Reconciler) computeVMUsage(
	ctx context.Context,
	flavorGroups map[string]knowledge.FlavorGroupFeature,
	hvs []hv1.Hypervisor,
) map[vmUsageKey]vmUsage {

	logger := LoggerFromContext(ctx)
	result := make(map[vmUsageKey]vmUsage)
	if c.vmSource == nil {
		return result
	}

	hvList := &hv1.HypervisorList{Items: hvs}
	vms, err := c.vmSource.ListVMsOnHypervisors(ctx, hvList, true)
	if err != nil {
		logger.Error(err, "failed to list VMs for usage computation, running fields will retain last known values")
		return result
	}

	// Pre-populate all (flavorGroup, AZ) pairs with fresh=true and zero resources.
	// This ensures that groups with no running VMs still get fresh=true so that
	// RunningInstances/RunningResources are correctly zeroed out in the CRD.
	azs := availabilityZones(hvs)
	for groupName := range flavorGroups {
		for _, az := range azs {
			result[vmUsageKey{group: groupName, az: az}] = vmUsage{fresh: true}
		}
	}

	flavorToGroup := make(map[string]string)
	flavorMemBytes := make(map[string]int64)
	flavorVCPUs := make(map[string]int64)
	for groupName, gd := range flavorGroups {
		for _, f := range gd.Flavors {
			flavorToGroup[f.Name] = groupName
			flavorMemBytes[f.Name] = int64(f.MemoryMB) * 1024 * 1024 //nolint:gosec
			flavorVCPUs[f.Name] = int64(f.VCPUs)                     //nolint:gosec
		}
	}

	for _, vm := range vms {
		groupName, ok := flavorToGroup[vm.FlavorName]
		if !ok {
			continue
		}
		key := vmUsageKey{group: groupName, az: vm.AvailabilityZone}
		u := result[key]
		if u.resources == nil {
			u.resources = make(map[string]int64)
		}
		u.instances++
		u.resources[ResourceMemory] += flavorMemBytes[vm.FlavorName]
		u.resources[ResourceCores] += flavorVCPUs[vm.FlavorName]
		u.fresh = true
		result[key] = u
	}
	return result
}

// hvRemainingResources returns remaining schedulable resources after subtracting
// current allocations and active reservation blocks.
// blockedResources uses ResourceMemory/ResourceCores keys.
// Returns nil if the hypervisor has no capacity data.
func hvRemainingResources(hv hv1.Hypervisor, blockedResources map[string]int64) map[string]int64 {
	effCap := hv.Status.EffectiveCapacity
	if effCap == nil {
		effCap = hv.Status.Capacity
	}
	if effCap == nil {
		return nil
	}

	result := make(map[string]int64, 2)

	if qty, ok := effCap[hv1.ResourceMemory]; ok {
		mem := qty.Value()
		if alloc, ok := hv.Status.Allocation[hv1.ResourceMemory]; ok {
			mem -= alloc.Value()
		}
		mem -= blockedResources[ResourceMemory]
		if mem < 0 {
			mem = 0
		}
		result[ResourceMemory] = mem
	}

	if qty, ok := effCap[hv1.ResourceCPU]; ok {
		cpu := qty.Value()
		if alloc, ok := hv.Status.Allocation[hv1.ResourceCPU]; ok {
			cpu -= alloc.Value()
		}
		cpu -= blockedResources[ResourceCores]
		if cpu < 0 {
			cpu = 0
		}
		result[ResourceCores] = cpu
	}

	return result
}

// probeGroup probes all flavors in a single group for one AZ and returns the result.
// It preserves stale per-flavor values from the existing CRD on individual probe failures.
func (c *Reconciler) probeGroup(
	ctx context.Context,
	groupName string,
	groupData knowledge.FlavorGroupFeature,
	az string,
	hvByName map[string]hv1.Hypervisor,
	blockedByReservations map[string]map[string]int64,
) (probeGroupResult, error) {

	logger := LoggerFromContext(ctx)

	smallestFlavorBytes := int64(groupData.SmallestFlavor.MemoryMB) * 1024 * 1024 //nolint:gosec
	if smallestFlavorBytes <= 0 {
		return probeGroupResult{}, fmt.Errorf("smallest flavor %q has invalid memory %d MB",
			groupData.SmallestFlavor.Name, groupData.SmallestFlavor.MemoryMB)
	}

	// Load existing per-flavor data to preserve stale values on probe failure.
	crdName := crdNameFor(groupName, az)
	var existing v1alpha1.FlavorGroupCapacity
	if err := c.client.Get(ctx, types.NamespacedName{Name: crdName}, &existing); err != nil && !apierrors.IsNotFound(err) {
		return probeGroupResult{}, fmt.Errorf("failed to get FlavorGroupCapacity %s: %w", crdName, err)
	}
	existingByName := make(map[string]v1alpha1.FlavorCapacityStatus, len(existing.Status.Flavors))
	for _, f := range existing.Status.Flavors {
		existingByName[f.FlavorName] = f
	}

	// Probe all flavors. Sort for stable CRD output.
	flavors := make([]knowledge.FlavorInGroup, len(groupData.Flavors))
	copy(flavors, groupData.Flavors)
	sort.Slice(flavors, func(i, j int) bool { return flavors[i].Name < flavors[j].Name })

	allFresh := true
	newFlavors := make([]v1alpha1.FlavorCapacityStatus, 0, len(flavors))
	var smallestCandidates []string
	var smallestTotalCandidates []string

	for _, flavor := range flavors {
		cur := existingByName[flavor.Name]
		cur.FlavorName = flavor.Name

		totalVMSlots, totalHosts, totalCandidates, totalResult, totalErr := c.probeScheduler(ctx, flavor, az, c.config.TotalPipeline, hvByName, true, nil)
		placeableVMs, placeableHosts, candidates, _, placeableErr := c.probeScheduler(ctx, flavor, az, c.config.PlaceablePipeline, hvByName, false, blockedByReservations)

		if totalErr != nil {
			allFresh = false
		} else {
			cur.TotalCapacityVMSlots = totalVMSlots
			cur.TotalCapacityHosts = totalHosts
			if totalVMSlots == 0 {
				// Log on first occurrence (flavor not yet in CRD) or on regression (was > 0).
				// Skips subsequent reconciles where the flavor was already recorded as 0.
				if prev, existed := existingByName[flavor.Name]; !existed || prev.TotalCapacityVMSlots > 0 {
					hvInAZ := 0
					for _, hv := range hvByName {
						if hv.Labels["topology.kubernetes.io/zone"] == az {
							hvInAZ++
						}
					}
					type filterStep struct {
						Name      string
						Remaining int
					}
					filterSteps := make([]filterStep, 0, len(totalResult.StepResults))
					for _, s := range totalResult.StepResults {
						filterSteps = append(filterSteps, filterStep{Name: s.StepName, Remaining: len(s.Activations)})
					}
					logger.Info("flavor has zero total capacity slots on empty datacenter",
						"flavorGroup", groupName,
						"az", az,
						"flavor", flavor.Name,
						"previousSlots", prev.TotalCapacityVMSlots,
						"hypervisorsInAZ", hvInAZ,
						"pipeline", c.config.TotalPipeline,
						"extraSpecs", flavor.ExtraSpecs,
						"filterSteps", filterSteps,
					)
				}
			}
		}
		if placeableErr != nil {
			allFresh = false
		} else {
			cur.PlaceableVMs = placeableVMs
			cur.PlaceableHosts = placeableHosts
		}
		// Capture the smallest flavor's candidates: placeable (split inputs) and total (all
		// eligible hosts incl. occupied ones, for InstalledRawCapacity).
		if flavor.Name == groupData.SmallestFlavor.Name {
			if placeableErr == nil {
				smallestCandidates = candidates
			}
			if totalErr == nil {
				smallestTotalCandidates = totalCandidates
			}
		}
		newFlavors = append(newFlavors, cur)
	}

	committedCapacity, committedErr := c.sumCommittedCapacity(ctx, groupName, az, smallestFlavorBytes)
	if committedErr != nil {
		logger.Error(committedErr, "failed to sum committed capacity", "flavorGroup", groupName, "az", az)
		committedCapacity = 0
	}

	return probeGroupResult{
		groupName:               groupName,
		groupData:               groupData,
		flavors:                 newFlavors,
		allFresh:                allFresh,
		smallestCandidates:      smallestCandidates,
		smallestTotalCandidates: smallestTotalCandidates,
		committedCapacity:       committedCapacity,
	}, nil
}

// buildSplitInputs constructs the HostState map and GroupInput slice needed by SplitCapacity.
// Only groups where all probes succeeded are included.
func buildSplitInputs(
	results []probeGroupResult,
	hvByName map[string]hv1.Hypervisor,
	blockedByReservations map[string]map[string]int64,
	az string,
	logger logr.Logger,
) (groupInputs []GroupInput, hosts map[string]HostState) {

	hosts = make(map[string]HostState)
	groupInputs = make([]GroupInput, 0, len(results))

	for _, r := range results {
		if !r.allFresh || r.smallestCandidates == nil {
			continue
		}
		flavorMemBytes := int64(r.groupData.SmallestFlavor.MemoryMB) * 1024 * 1024 //nolint:gosec
		flavorVCPUs := int64(r.groupData.SmallestFlavor.VCPUs)                     //nolint:gosec

		candidateHosts := make([]string, 0, len(r.smallestCandidates))
		for _, h := range r.smallestCandidates {
			candidateHosts = append(candidateHosts, h)
			if _, ok := hosts[h]; !ok {
				hv, hvOk := hvByName[h]
				if !hvOk {
					continue
				}
				remaining := hvRemainingResources(hv, blockedByReservations[h])
				if remaining == nil {
					continue
				}
				hosts[h] = HostState{Remaining: remaining}
				usableSlots := flavorSlots(remaining, flavorMemBytes, flavorVCPUs)
				strandedMem := remaining[ResourceMemory] - usableSlots*flavorMemBytes
				strandedCPU := remaining[ResourceCores] - usableSlots*flavorVCPUs
				logger.V(1).Info("candidate host slot details", "az", az, "flavorGroup", r.groupName, "host", h,
					"usableSlots", usableSlots,
					"strandedMemoryGiB", strandedMem/(1024*1024*1024),
					"strandedCores", strandedCPU)
			}
		}
		sort.Strings(candidateHosts) // stable order
		groupInputs = append(groupInputs, GroupInput{
			Name: r.groupName,
			FlavorResources: map[string]int64{
				ResourceMemory: flavorMemBytes,
				ResourceCores:  flavorVCPUs,
			},
			CandidateHosts: candidateHosts,
		})
	}
	return groupInputs, hosts
}

// reconcileAZ probes all flavor groups in one AZ, splits capacity across groups,
// and writes one FlavorGroupCapacity CRD per group that had all probes succeed.
func (c *Reconciler) reconcileAZ(
	ctx context.Context,
	az string,
	flavorGroups map[string]knowledge.FlavorGroupFeature,
	hvByName map[string]hv1.Hypervisor,
	blockedByReservations map[string]map[string]int64,
	committedByGroupAZ map[vmUsageKey]map[string]int64,
	failoverByGroupAZ map[vmUsageKey]map[string]int64,
	usageByKey map[vmUsageKey]vmUsage,
	reservations []v1alpha1.Reservation,
) {

	logger := LoggerFromContext(ctx)

	groupNames := make([]string, 0, len(flavorGroups))
	for name := range flavorGroups {
		groupNames = append(groupNames, name)
	}
	sort.Strings(groupNames)

	results := make([]probeGroupResult, 0, len(groupNames))
	for _, groupName := range groupNames {
		r, err := c.probeGroup(ctx, groupName, flavorGroups[groupName], az, hvByName, blockedByReservations)
		if err != nil {
			logger.Error(err, "skipping flavor group", "flavorGroup", groupName, "az", az)
			continue
		}
		results = append(results, r)
	}

	groupInputs, hosts := buildSplitInputs(results, hvByName, blockedByReservations, az, logger)
	freeResources, exclusiveResources, unassigned, strandedByHost, exclusiveHosts := SplitCapacity(groupInputs, hosts)

	if unassigned[ResourceMemory] > 0 || unassigned[ResourceCores] > 0 {
		groupNames := make([]string, 0, len(groupInputs))
		hostToGroups := make(map[string][]string)
		for _, g := range groupInputs {
			groupNames = append(groupNames, g.Name)
			for _, h := range g.CandidateHosts {
				hostToGroups[h] = append(hostToGroups[h], g.Name)
			}
		}
		logger.Info("fragmented capacity not assigned to any group",
			"az", az,
			"unassignedMemoryGiB", unassigned[ResourceMemory]/(1024*1024*1024),
			"unassignedCores", unassigned[ResourceCores],
			"candidateHosts", len(hosts),
			"groups", groupNames)
		for host, res := range strandedByHost {
			logger.V(1).Info("stranded host resources after split",
				"az", az,
				"host", host,
				"strandedMemoryGiB", res[ResourceMemory]/(1024*1024*1024),
				"strandedCores", res[ResourceCores],
				"eligibleGroups", hostToGroups[host])
		}
	}

	// Write one CRD per group. For groups with failed probes, mark Ready=False so the
	// capacity API can detect staleness and return 5xx rather than serving stale data silently.
	// ExclusivelyRawCapacity is computed differently per group:
	//   - Variable-ratio groups (GP) consume it for the _ram report and are a single group with
	//     exclusive hosts, so we sum effective capacity over ALL eligible hosts (the smallest
	//     flavor's empty-datacenter candidates, incl. fully occupied ones) — avoiding the
	//     occupied-host dropout a placeable-only sum would suffer.
	//   - Fixed-ratio groups (HANA) never read it and share hosts across multiple flavor groups, so
	//     an all-eligible sum would double-count. We keep the split-assigned exclusiveHosts sum,
	//     which stays disjoint across groups and non-double-counted.
	rawExclusiveByGroup := make(map[string]map[string]int64, len(results))
	for _, r := range results {
		if r.groupData.HasFixedRamCoreRatio() {
			rawExclusiveByGroup[r.groupName] = sumEffectiveCapacity(exclusiveHosts[r.groupName], hvByName)
		} else {
			// FIXME: summing all total candidates assumes variable-ratio groups have disjoint host sets.
			// If two variable-ratio groups share hosts, their smallestTotalCandidates overlap and ExclusivelyRawCapacity double-counts those hosts.
			rawExclusiveByGroup[r.groupName] = sumEffectiveCapacity(r.smallestTotalCandidates, hvByName)
		}
	}

	// New model (docs/03-reservations-and-inventory/07-capacity-reporting.md): one disjoint
	// per-host split of available(h) = total − failover, with running + committed-unused pinned
	// per group as occupied (the capacity ≥ usage floor). Computed here during the transition;
	// hoist to reconcileAll once the legacy split above is removed.
	var reservationList v1alpha1.ReservationList
	if err := c.client.List(ctx, &reservationList); err != nil {
		logger.Error(err, "failed to list reservations for attribution", "az", az)
	}
	available := availableByHost(hvByName, reservationList.Items)
	var vms []reservations.VM
	if c.vmSource != nil {
		hvs := make([]hv1.Hypervisor, 0, len(hvByName))
		for _, hv := range hvByName {
			hvs = append(hvs, hv)
		}
		vms, _ = c.vmSource.ListVMsOnHypervisors(ctx, &hv1.HypervisorList{Items: hvs}, true)
	}
	occupied := mergeOccupied(
		runningByGroupHost(vms, flavorGroups),
		committedUnusedByGroupHost(reservationList.Items, flavorGroups),
	)
	attributionInputs := make([]GroupInput, 0, len(results))
	for _, r := range results {
		if !r.allFresh {
			continue
		}
		attributionInputs = append(attributionInputs, GroupInput{
			Name: r.groupName,
			FlavorResources: map[string]int64{
				ResourceMemory: int64(r.groupData.SmallestFlavor.MemoryMB) * 1024 * 1024, //nolint:gosec // flavor memory bounded by specs
				ResourceCores:  int64(r.groupData.SmallestFlavor.VCPUs),                  //nolint:gosec // vCPUs bounded by specs
			},
			CandidateHosts: r.smallestTotalCandidates,
		})
	}
	attributed := SplitWithFloor(attributionInputs, available, occupied)

	for _, r := range results {
		if !r.allFresh {
			if err := c.markCRDNotReady(ctx, r.groupName, az); err != nil {
				logger.Error(err, "failed to mark FlavorGroupCapacity CRD not-ready",
					"flavorGroup", r.groupName, "az", az)
			}
			continue
		}
		if err := c.writeCRD(ctx, r.groupName, r.groupData, az,
			r.flavors, r.committedCapacity,
			usageByKey[vmUsageKey{r.groupName, az}],
			freeResources[r.groupName],
			exclusiveResources[r.groupName],
			rawExclusiveByGroup[r.groupName],
			committedByGroupAZ[vmUsageKey{r.groupName, az}],
			failoverByGroupAZ[vmUsageKey{r.groupName, az}],
			toAttributedCapacity(attributed[r.groupName]),
		); err != nil {
			logger.Error(err, "failed to write FlavorGroupCapacity CRD",
				"flavorGroup", r.groupName, "az", az)
		}
	}

	if c.config.EnableGCMisplacedReservations {
		c.gcMisplacedReservations(ctx, results, az, hvByName, reservations, logger)
	}
}

// sumEffectiveCapacity sums the effective memory and CPU of the named hosts, keyed by
// ResourceMemory/ResourceCores. Falls back to raw Capacity when EffectiveCapacity is absent.
func sumEffectiveCapacity(hostNames []string, hvByName map[string]hv1.Hypervisor) map[string]int64 {
	raw := make(map[string]int64, 2)
	for _, hostName := range hostNames {
		hv, ok := hvByName[hostName]
		if !ok {
			continue
		}
		effCap := hv.Status.EffectiveCapacity
		if effCap == nil {
			effCap = hv.Status.Capacity
		}
		if qty, ok := effCap[hv1.ResourceMemory]; ok {
			raw[ResourceMemory] += qty.Value()
		}
		if qty, ok := effCap[hv1.ResourceCPU]; ok {
			raw[ResourceCores] += qty.Value()
		}
	}
	return raw
}

// computeTotalCapacity returns the maximum memory bytes and CPU cores representable
// by the flavor with the highest slot count in the group (empty-datacenter view).
func computeTotalCapacity(newFlavors []v1alpha1.FlavorCapacityStatus, flavorSpecByName map[string]knowledge.FlavorInGroup) (maxMemBytes, maxCPUCores int64) {
	for _, f := range newFlavors {
		spec, ok := flavorSpecByName[f.FlavorName]
		if !ok || f.TotalCapacityVMSlots <= 0 {
			continue
		}
		memBytes := f.TotalCapacityVMSlots * int64(spec.MemoryMB) * 1024 * 1024 //nolint:gosec
		cpuCores := f.TotalCapacityVMSlots * int64(spec.VCPUs)                  //nolint:gosec
		if memBytes > maxMemBytes {
			maxMemBytes = memBytes
		}
		if cpuCores > maxCPUCores {
			maxCPUCores = cpuCores
		}
	}
	return maxMemBytes, maxCPUCores
}

// writeCRD upserts one FlavorGroupCapacity CRD with fresh computed values.
func (c *Reconciler) writeCRD(
	ctx context.Context,
	groupName string,
	groupData knowledge.FlavorGroupFeature,
	az string,
	newFlavors []v1alpha1.FlavorCapacityStatus,
	committedCapacity int64,
	usage vmUsage,
	freeRes map[string]int64,
	exclusiveRes map[string]int64,
	exclusivelyRawRes map[string]int64,
	committedRes map[string]int64,
	failoverRes map[string]int64,
	attributed v1alpha1.AttributedCapacity,
) error {

	crdName := crdNameFor(groupName, az)

	var existing v1alpha1.FlavorGroupCapacity
	err := c.client.Get(ctx, types.NamespacedName{Name: crdName}, &existing)
	if apierrors.IsNotFound(err) {
		existing = v1alpha1.FlavorGroupCapacity{
			ObjectMeta: metav1.ObjectMeta{Name: crdName},
			Spec: v1alpha1.FlavorGroupCapacitySpec{
				FlavorGroup:      groupName,
				AvailabilityZone: az,
			},
		}
		if createErr := c.client.Create(ctx, &existing); createErr != nil {
			return fmt.Errorf("failed to create FlavorGroupCapacity %s: %w", crdName, createErr)
		}
	} else if err != nil {
		return fmt.Errorf("failed to get FlavorGroupCapacity %s: %w", crdName, err)
	}

	flavorSpecByName := make(map[string]knowledge.FlavorInGroup, len(groupData.Flavors))
	for _, f := range groupData.Flavors {
		flavorSpecByName[f.Name] = f
	}
	maxMemBytes, maxCPUCores := computeTotalCapacity(newFlavors, flavorSpecByName)

	patch := client.MergeFrom(existing.DeepCopy())
	existing.Status.Flavors = newFlavors
	existing.Status.CommittedCapacity = committedCapacity
	existing.Status.CommittedCapacityBytes = committedCapacity * int64(groupData.SmallestFlavor.MemoryMB) * 1024 * 1024 //nolint:gosec
	existing.Status.SmallestFlavorName = groupData.SmallestFlavor.Name
	existing.Status.TotalCapacity = map[string]resource.Quantity{
		string(v1alpha1.CommittedResourceTypeMemory): *resource.NewQuantity(maxMemBytes, resource.BinarySI),
		string(v1alpha1.CommittedResourceTypeCores):  *resource.NewQuantity(maxCPUCores, resource.DecimalSI),
	}
	// Only overwrite running fields when the VM data is fresh — a VMSource outage must not
	// zero out the last-known values while the CRD is still marked ready.
	if usage.fresh {
		existing.Status.RunningInstances = usage.instances
		existing.Status.RunningResources = resMapToQuantity(usage.resources)
	}
	existing.Status.FreeCapacity = resMapToQuantity(freeRes)
	existing.Status.ExclusivelyFreeCapacity = resMapToQuantity(exclusiveRes)
	existing.Status.ExclusivelyRawCapacity = resMapToQuantity(exclusivelyRawRes)
	existing.Status.ExclusivelyCommittedReservedCapacity = resMapToQuantity(committedRes)
	existing.Status.ExclusivelyFailoverReservedCapacity = resMapToQuantity(failoverRes)
	var exclusivelyFreeSlots int64
	if flavorMemBytes := int64(groupData.SmallestFlavor.MemoryMB) * 1024 * 1024; flavorMemBytes > 0 { //nolint:gosec
		flavorVCPUs := int64(groupData.SmallestFlavor.VCPUs) //nolint:gosec
		exclusivelyFreeSlots = flavorSlots(exclusiveRes, flavorMemBytes, flavorVCPUs)
		existing.Status.ExclusivelyFreeSlots = exclusivelyFreeSlots
		existing.Status.ExclusivelyCommittedReservedSlots = flavorSlots(committedRes, flavorMemBytes, flavorVCPUs)
		existing.Status.ExclusivelyFailoverReservedSlots = flavorSlots(failoverRes, flavorMemBytes, flavorVCPUs)
		// Slot-quantize running consumption the same way, so a VM larger than the smallest flavor
		// counts as the several slots it occupies rather than one instance. Guarded by fresh for the
		// same reason as RunningInstances above.
		if usage.fresh {
			existing.Status.RunningSlots = flavorSlots(usage.resources, flavorMemBytes, flavorVCPUs)
		}
	}
	existing.Status.Attributed = &attributed
	existing.Status.LastReconcileAt = metav1.Now()

	freshCondition := metav1.Condition{
		Type:               v1alpha1.FlavorGroupCapacityConditionReady,
		ObservedGeneration: existing.Generation,
		Status:             metav1.ConditionTrue,
		Reason:             "ReconcileSucceeded",
		Message:            "capacity data is up-to-date",
	}
	meta.SetStatusCondition(&existing.Status.Conditions, freshCondition)

	if patchErr := c.client.Status().Patch(ctx, &existing, patch); patchErr != nil {
		return fmt.Errorf("failed to patch FlavorGroupCapacity %s status: %w", crdName, patchErr)
	}
	return nil
}

// markCRDNotReady sets Ready=False on an existing FlavorGroupCapacity CRD without touching
// any other status fields, preserving the last-known capacity values for operator inspection.
// If the CRD does not exist yet it is a no-op.
func (c *Reconciler) markCRDNotReady(ctx context.Context, groupName, az string) error {
	crdName := crdNameFor(groupName, az)
	var existing v1alpha1.FlavorGroupCapacity
	if err := c.client.Get(ctx, types.NamespacedName{Name: crdName}, &existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get FlavorGroupCapacity %s: %w", crdName, err)
	}
	patch := client.MergeFrom(existing.DeepCopy())
	meta.SetStatusCondition(&existing.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.FlavorGroupCapacityConditionReady,
		ObservedGeneration: existing.Generation,
		Status:             metav1.ConditionFalse,
		Reason:             "ReconcileFailed",
		Message:            "one or more scheduler probes failed; capacity data may be stale",
	})
	if err := c.client.Status().Patch(ctx, &existing, patch); err != nil {
		return fmt.Errorf("failed to patch FlavorGroupCapacity %s status: %w", crdName, err)
	}
	return nil
}

// probeScheduler calls the scheduler and returns slot count, host count, candidate host names,
// and the full pipeline result (carrying StepResults for caller diagnostics).
// assumeEmptyHosts=true (total probe) assumes empty hosts: raw effective capacity, ignoring both
// running instances and all reservations. false (placeable probe) subtracts workloads and lets
// reservations block.
func (c *Reconciler) probeScheduler(
	ctx context.Context,
	flavor knowledge.FlavorInGroup,
	az, pipeline string,
	hvByName map[string]hv1.Hypervisor,
	assumeEmptyHosts bool,
	blockedByReservations map[string]map[string]int64,
) (capacity, hosts int64, candidateHosts []string, result sched.PlacementResult, err error) {

	flavorBytes := int64(flavor.MemoryMB) * 1024 * 1024 //nolint:gosec
	if flavorBytes <= 0 {
		return 0, 0, nil, sched.PlacementResult{}, fmt.Errorf("flavor %q has invalid memory %d MB", flavor.Name, flavor.MemoryMB)
	}
	flavorVCPUs := int64(flavor.VCPUs) //nolint:gosec

	// Build EligibleHosts from all known hypervisors so that novaLimitHostsToRequest
	// (which filters the response to hosts present in the request) does not zero out
	// the result. The AZ filter in the pipeline handles narrowing to the correct AZ.
	eligibleHosts := make([]schedulerapi.ExternalSchedulerHost, 0, len(hvByName))
	for name := range hvByName {
		eligibleHosts = append(eligibleHosts, schedulerapi.ExternalSchedulerHost{ComputeHost: name})
	}

	// Total probe assumes empty hosts (raw hardware capacity, no workloads or
	// reservations). Placeable probe counts workloads and reservations as capacity blocks.
	probeHosts := make([]sched.Host, 0, len(eligibleHosts))
	probeWeights := make(map[string]float64, len(eligibleHosts))
	for _, h := range eligibleHosts {
		probeHosts = append(probeHosts, sched.Host{ComputeHost: h.ComputeHost, HypervisorHostname: h.HypervisorHostname})
		probeWeights[h.ComputeHost] = 0.0
	}
	// Honor the flavor's trait and hypervisor-type constraints so the probe only
	// counts compatible hosts (the typed request is built directly, so
	// filter_has_requested_traits/filter_capabilities would otherwise see empty
	// slices and become no-ops). No hypervisor-type default — only match when the
	// flavor names one.
	requiredTraits, forbiddenTraits := schedulerapi.SplitTraits(flavor.ExtraSpecs)
	out, err := c.scheduler.RunWithoutLock(ctx, sched.PlacementRequest{
		Pipeline:              pipeline,
		GatherAllCandidates:   true,
		HypervisorFamily:      schedulerapi.HypervisorFamilyKVM,
		Hosts:                 probeHosts,
		Weights:               probeWeights,
		Intent:                schedulerapi.CapacityProbeIntent,
		InstanceUUID:          "capacity-" + flavor.Name,
		NumInstances:          1, // probe a single flavor slot; NumInstances must be >= 1 or capacity/bin-pack math treats the host as free
		ProjectID:             "cortex-capacity-probe",
		AvailabilityZone:      az,
		RequiredTraits:        requiredTraits,
		ForbiddenTraits:       forbiddenTraits,
		RequestedCapabilities: schedulerapi.HypervisorTypeCapability(flavor.ExtraSpecs, false),
		AcceleratorsRequested: schedulerapi.RequestsAccelerators(flavor.ExtraSpecs),
		InstanceCapacity:      schedulerapi.CapacityFromVCPUsMemoryMB(flavor.VCPUs, flavor.MemoryMB),
		Options: scheduling.Options{
			ReadOnly:                      true,
			AssumeEmptyHosts:              assumeEmptyHosts,
			SkipInflight:                  true,
			SkipCommittedResourceTracking: true,
		},
	}, nil, nil)
	if err != nil {
		return 0, 0, nil, sched.PlacementResult{}, fmt.Errorf("scheduler call failed (pipeline=%s): %w", pipeline, err)
	}

	for _, hostName := range out.OrderedHosts {
		hv, ok := hvByName[hostName]
		if !ok {
			continue
		}
		var resources map[string]int64
		if assumeEmptyHosts {
			effCap := hv.Status.EffectiveCapacity
			if effCap == nil {
				effCap = hv.Status.Capacity
			}
			if effCap == nil {
				continue
			}
			memCap, ok := effCap[hv1.ResourceMemory]
			if !ok {
				continue
			}
			resources = map[string]int64{ResourceMemory: memCap.Value()}
			if cpuCap, ok := effCap[hv1.ResourceCPU]; ok {
				resources[ResourceCores] = cpuCap.Value()
			}
		} else {
			resources = hvRemainingResources(hv, blockedByReservations[hostName])
			if resources == nil {
				continue
			}
		}
		if slots := flavorSlots(resources, flavorBytes, flavorVCPUs); slots > 0 {
			capacity += slots
			candidateHosts = append(candidateHosts, hostName)
		}
	}
	hosts = int64(len(candidateHosts))
	return capacity, hosts, candidateHosts, out, nil
}

// blockedResourcesByHost returns total reservation-blocked resources per host.
// Both TargetHost and Status.Host are blocked; migration blocks both simultaneously.
// The inner map uses ResourceMemory and ResourceCores keys.
func (c *Reconciler) blockedResourcesByHost(ctx context.Context) (map[string]map[string]int64, error) {
	var list v1alpha1.ReservationList
	if err := c.client.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("failed to list reservations: %w", err)
	}

	blocked := make(map[string]map[string]int64)
	for i := range list.Items {
		res := &list.Items[i]

		hostsToBlock := make(map[string]struct{})
		if res.Spec.TargetHost != "" {
			hostsToBlock[res.Spec.TargetHost] = struct{}{}
		}
		if res.Status.Host != "" {
			hostsToBlock[res.Status.Host] = struct{}{}
		}
		if len(hostsToBlock) == 0 {
			continue
		}

		resourcesToBlock := capacitypkg.ReservationEffectivelyBlockedCapacity(*res)
		for host := range hostsToBlock {
			if blocked[host] == nil {
				blocked[host] = make(map[string]int64)
			}
			if qty, ok := resourcesToBlock[hv1.ResourceMemory]; ok {
				blocked[host][ResourceMemory] += qty.Value()
			}
			if qty, ok := resourcesToBlock[hv1.ResourceCPU]; ok {
				blocked[host][ResourceCores] += qty.Value()
			}
		}
	}
	return blocked, nil
}

// reservedResourcesByGroupAZ sums reservation-blocked capacity per (group, AZ), attributing each
// reservation by its own ResourceGroup rather than by host — so a host fully packed by empty
// reservations still counts. Results are split into two disjoint buckets by reservation type:
// committed (unfilled committed-resource slots, which stay in reported capacity) and failover
// (hardware held out of service for host evacuation, which is excluded from reported capacity).
// Only placed reservations are included, each once.
func (c *Reconciler) reservedResourcesByGroupAZ(
	ctx context.Context,
	flavorGroups map[string]knowledge.FlavorGroupFeature,
	hvByName map[string]hv1.Hypervisor,
) (committed, failover map[vmUsageKey]map[string]int64, err error) {

	logger := LoggerFromContext(ctx)
	var list v1alpha1.ReservationList
	if err := c.client.List(ctx, &list); err != nil {
		return nil, nil, fmt.Errorf("failed to list reservations: %w", err)
	}

	flavorToGroup := make(map[string]string)
	for groupName, gd := range flavorGroups {
		for _, f := range gd.Flavors {
			flavorToGroup[f.Name] = groupName
		}
	}

	committed = make(map[vmUsageKey]map[string]int64)
	failover = make(map[vmUsageKey]map[string]int64)
	for i := range list.Items {
		res := &list.Items[i]
		// Only committed and failover reservations represent capacity that is reserved but
		// empty; in-flight reservations are VMs in buildup and are counted as running instead.
		if res.Spec.Type != v1alpha1.ReservationTypeCommittedResource && res.Spec.Type != v1alpha1.ReservationTypeFailover {
			continue
		}
		host := res.Status.Host
		if host == "" {
			host = res.Spec.TargetHost
		}
		if host == "" {
			continue // pending; reported on a later cycle once placed
		}
		hv, ok := hvByName[host]
		if !ok {
			continue // host is not a known hypervisor in this cluster
		}
		az := hv.Labels["topology.kubernetes.io/zone"]
		if az == "" {
			continue
		}
		group, ok := resolveReservationGroup(res, flavorGroups, flavorToGroup)
		if !ok {
			logger.Info("reservation could not be attributed to a flavor group; its reserved capacity is not reported",
				"reservation", res.Name, "type", res.Spec.Type, "az", az)
			continue
		}
		blockedRes := capacitypkg.ReservationEffectivelyBlockedCapacity(*res)
		// Route each reservation to exactly one bucket by type; the two are disjoint.
		bucket := committed
		if res.Spec.Type == v1alpha1.ReservationTypeFailover {
			bucket = failover
		}
		key := vmUsageKey{group: group, az: az}
		if bucket[key] == nil {
			bucket[key] = make(map[string]int64)
		}
		if qty, ok := blockedRes[hv1.ResourceMemory]; ok {
			bucket[key][ResourceMemory] += qty.Value()
		}
		if qty, ok := blockedRes[hv1.ResourceCPU]; ok {
			bucket[key][ResourceCores] += qty.Value()
		}
	}
	return committed, failover, nil
}

// resolveReservationGroup returns the flavor group a reservation belongs to. Committed reservations
// carry the group directly; failover reservations carry the group name, or the flavor name (resolved
// to its group) when useFlavorGroupResources is disabled. Returns false if none can be determined.
func resolveReservationGroup(
	res *v1alpha1.Reservation,
	flavorGroups map[string]knowledge.FlavorGroupFeature,
	flavorToGroup map[string]string,
) (string, bool) {

	switch res.Spec.Type {
	case v1alpha1.ReservationTypeCommittedResource:
		if res.Spec.CommittedResourceReservation == nil {
			return "", false
		}
		if g := res.Spec.CommittedResourceReservation.ResourceGroup; g != "" {
			if _, ok := flavorGroups[g]; ok {
				return g, true
			}
		}
		return "", false
	case v1alpha1.ReservationTypeFailover:
		if res.Spec.FailoverReservation == nil {
			return "", false
		}
		g := res.Spec.FailoverReservation.ResourceGroup
		if _, ok := flavorGroups[g]; ok {
			return g, true
		}
		if group, ok := flavorToGroup[g]; ok {
			return group, true
		}
		return "", false
	default:
		return "", false
	}
}

// sumCommittedCapacity sums active CommittedResource amounts (memory type, guaranteed/confirmed)
// for the given (flavorGroup, az) pair. Returns the total in smallest-flavor slots.
func (c *Reconciler) sumCommittedCapacity(ctx context.Context, groupName, az string, smallestFlavorBytes int64) (int64, error) {
	var list v1alpha1.CommittedResourceList
	if err := c.client.List(ctx, &list); err != nil {
		return 0, fmt.Errorf("failed to list CommittedResources: %w", err)
	}

	var total int64
	for _, cr := range list.Items {
		if cr.Spec.FlavorGroupName != groupName {
			continue
		}
		if cr.Spec.AvailabilityZone != az {
			continue
		}
		if cr.Spec.ResourceType != v1alpha1.CommittedResourceTypeMemory {
			continue
		}
		if !cr.IsActive() {
			continue
		}
		amount := cr.Spec.Amount
		if cr.Status.AcceptedSpec != nil {
			amount = cr.Status.AcceptedSpec.Amount
		}
		if bytes := amount.Value(); bytes > 0 {
			total += bytes / smallestFlavorBytes
		}
	}
	return total, nil
}

// gcMisplacedReservations deletes committed-resource reservations that are placed on hosts
// no longer structurally allowed for their flavor group. It is called once per AZ from
// reconcileAZ after all probeGroup results are ready.
//
// A reservation is deleted when: Status.Host is set, its flavor group is known, the host is in
// this AZ, and the host is NOT in the flavor group's empty-datacenter allowed host set
// (smallestTotalCandidates). Fail-open: groups where allFresh=false or
// smallestTotalCandidates is nil are skipped, never deleted. Returns the number of reservations deleted.
func (c *Reconciler) gcMisplacedReservations(
	ctx context.Context,
	results []probeGroupResult,
	az string,
	hvByName map[string]hv1.Hypervisor,
	reservations []v1alpha1.Reservation,
	logger logr.Logger,
) int {
	// Build allowed-host sets per group from the empty-datacenter probe.
	// Only include groups where data is fresh — fail open otherwise.
	allowedByGroup := make(map[string]map[string]struct{}, len(results))
	for _, r := range results {
		if !r.allFresh || r.smallestTotalCandidates == nil {
			continue
		}
		set := make(map[string]struct{}, len(r.smallestTotalCandidates))
		for _, h := range r.smallestTotalCandidates {
			set[h] = struct{}{}
		}
		allowedByGroup[r.groupName] = set
	}
	if len(allowedByGroup) == 0 {
		return 0
	}

	// Pre-initialize the counter for every group being processed so the metric is visible
	// at zero as soon as the GC flag is active, even when no slots are deleted this cycle.
	if c.monitor != nil {
		for groupName := range allowedByGroup {
			c.monitor.InitMisplacedReservationGCMetric(groupName, az)
		}
	}

	deleted := 0
	for i := range reservations {
		res := &reservations[i]
		host := res.Status.Host
		if host == "" {
			continue // not yet placed
		}
		if res.Spec.CommittedResourceReservation == nil {
			continue
		}
		group := res.Spec.CommittedResourceReservation.ResourceGroup
		if group == "" {
			continue
		}
		allowed, ok := allowedByGroup[group]
		if !ok {
			continue // fail open: host set unavailable for this group
		}
		// Only handle slots whose host belongs to this AZ.
		hv, hvOK := hvByName[host]
		if !hvOK {
			continue // host unknown, skip
		}
		if hv.Labels["topology.kubernetes.io/zone"] != az {
			continue // handled by the other AZ's reconcile pass
		}
		if _, hostOK := allowed[host]; hostOK {
			continue // host is structurally allowed
		}
		logger.Info("gc: deleting misplaced CR reservation — host not in flavor group allowed set",
			"reservation", res.Name, "flavorGroup", group, "host", host, "az", az)
		if err := c.client.Delete(ctx, res); client.IgnoreNotFound(err) != nil {
			logger.Error(err, "gc: failed to delete misplaced CR reservation", "reservation", res.Name)
			continue
		}
		if c.monitor != nil {
			c.monitor.RecordMisplacedReservationGCd(group, az)
		}
		deleted++
	}
	if deleted > 0 {
		logger.Info("gc: misplaced CR reservations deleted", "az", az, "count", deleted)
	}
	return deleted
}

// resMapToQuantity converts a raw resource map to a map[string]resource.Quantity.
func resMapToQuantity(res map[string]int64) map[string]resource.Quantity {
	if len(res) == 0 {
		return nil
	}
	out := make(map[string]resource.Quantity, len(res))
	for k, v := range res {
		switch k {
		case ResourceMemory:
			out[k] = *resource.NewQuantity(v, resource.BinarySI)
		case ResourceCores:
			out[k] = *resource.NewQuantity(v, resource.DecimalSI)
		}
	}
	return out
}

// availabilityZones returns a sorted, deduplicated list of AZs from Hypervisor CRD labels.
func availabilityZones(hvs []hv1.Hypervisor) []string {
	azSet := make(map[string]struct{})
	for _, hv := range hvs {
		if az, ok := hv.Labels["topology.kubernetes.io/zone"]; ok && az != "" {
			azSet[az] = struct{}{}
		}
	}
	azs := make([]string, 0, len(azSet))
	for az := range azSet {
		azs = append(azs, az)
	}
	sort.Strings(azs)
	return azs
}

// crdNameFor produces a collision-safe DNS label for a (flavorGroup, az) pair.
// A 6-hex-char FNV-1a hash of the raw inputs is appended so that pairs differing only
// by characters that sanitise identically (e.g. "." vs "-") still get unique names.
func crdNameFor(flavorGroup, az string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(flavorGroup + "\x00" + az))
	suffix := fmt.Sprintf("%06x", h.Sum32()&0xFFFFFF)

	prefix := strings.ToLower(flavorGroup + "-" + az)
	prefix = strings.ReplaceAll(prefix, "_", "-")
	prefix = strings.ReplaceAll(prefix, ".", "-")
	if len(prefix) > 56 { // 56 + "-" + 6 = 63 chars (DNS label limit)
		prefix = prefix[:56]
	}
	return prefix + "-" + suffix
}
