// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
	"github.com/cobaltcore-dev/cortex/pkg/capacity"
	"github.com/cobaltcore-dev/cortex/pkg/multicluster"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
)

// HostReservationController reconciles Hypervisor objects: on VM arrival it runs a
// host-local allocation pass to annotate matching CR slots, then detects and remediates
// committed-resource oversubscription.
type HostReservationController struct {
	client.Client
	Conf     ReservationControllerConfig
	Monitor  *ReservationControllerMonitor
	VMSource reservations.VMSource // optional; when non-nil, enables the host-local allocation pass

	// mu guards the firstSeen/lastCheck maps only — hosts may reconcile in parallel and share these maps
	// firstSeen tracks when a violation was first detected per host (grace period before eviction)
	// lastCheck tracks when a host's oversubscription check last ran (eviction rate limit)
	// Intentionally in memory rather than persisted to an HV annotation.
	mu        sync.Mutex
	firstSeen map[string]time.Time
	lastCheck map[string]time.Time
}

func (r *HostReservationController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := LoggerFromContext(ctx).WithValues("component", "host-reservation", "host", req.Name)
	host := req.Name
	gracePeriod := r.Conf.OversubscriptionGracePeriod.Duration
	if gracePeriod == 0 {
		gracePeriod = 2 * time.Minute
	}
	minCheckInterval := r.Conf.OversubscriptionMinCheckInterval.Duration
	if minCheckInterval == 0 {
		minCheckInterval = 30 * time.Second
	}

	var hv hv1.Hypervisor
	if err := r.Get(ctx, req.NamespacedName, &hv); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	var allReservations v1alpha1.ReservationList
	if err := r.List(ctx, &allReservations, client.MatchingFields{reservations.IdxReservationByHost: host}); err != nil {
		return ctrl.Result{}, fmt.Errorf("list reservations for host %s: %w", host, err)
	}

	// The host-local allocation pass runs on every trigger: a VM arriving on the host must be
	// attributed to a matching CR slot within this reconcile cycle, so it is not rate-limited.
	if r.Conf.EnableHostLocalAllocation && r.VMSource != nil {
		annotated, err := runHostLocalAnnotationPass(ctx, r.Client, r.VMSource, host, &hv, allReservations.Items, logger)
		switch {
		case err != nil:
			logger.Error(err, "host-local allocation pass failed")
		case annotated > 0:
			logger.Info("host-local allocation pass complete", "annotated", annotated)
		default:
			logger.V(1).Info("host-local allocation pass complete", "annotated", annotated)
		}
	}

	if !r.Conf.EnableOversubscriptionCheck {
		return ctrl.Result{}, nil
	}

	// Oversubscription detection and eviction is rate-limited: eviction is disruptive, so we
	// bound how often a host can be acted on and give each eviction time to propagate before
	// re-evaluating. The annotation pass above intentionally bypasses this.
	if limited, remaining := r.isRateLimited(host, minCheckInterval); limited {
		logger.V(1).Info("oversubscription check rate limited", "remaining", remaining)
		return ctrl.Result{RequeueAfter: remaining}, nil
	}
	r.recordCheck(host)

	requeue, err := r.checkOversubscription(ctx, host, allReservations.Items, hv, gracePeriod)
	if err != nil {
		return ctrl.Result{}, err
	}
	if requeue > 0 {
		return ctrl.Result{RequeueAfter: requeue}, nil
	}
	return ctrl.Result{}, nil
}

// checkOversubscription detects and remediates oversubscription for a single host.
// Returns a requeue duration if the grace period is still running, 0 if resolved or no data.
func (r *HostReservationController) checkOversubscription(
	ctx context.Context,
	host string,
	allReservations []v1alpha1.Reservation,
	hv hv1.Hypervisor,
	gracePeriod time.Duration,
) (time.Duration, error) {

	logger := LoggerFromContext(ctx).WithValues("component", "host-reservation", "host", host)
	az := hv.Labels["topology.kubernetes.io/zone"]

	readyCond := meta.FindStatusCondition(hv.Status.Conditions, hv1.ConditionTypeReady)
	if readyCond == nil || readyCond.Status != metav1.ConditionTrue {
		logger.V(1).Info("hypervisor not ready, skipping oversubscription check")
		return 0, nil
	}

	violations := computeViolations(allReservations, hv)
	if violations == nil {
		logger.V(1).Info("no capacity data for host, skipping oversubscription check")
		return 0, nil
	}
	if len(violations) == 0 {
		if !r.firstSeenFor(host).IsZero() {
			logger.V(1).Info("host oversubscription resolved")
		}
		r.clearFirstSeen(host)
		r.Monitor.ClearHost(host, az)
		return 0, nil
	}

	r.updateMonitor(host, az, violations)

	firstSeen, isNew := r.getOrSetFirstSeen(host)
	if isNew {
		logger.V(1).Info("oversubscription first detected, grace period starting",
			"gracePeriod", gracePeriod, "violations", violations)
	}
	if elapsed := time.Since(firstSeen); elapsed < gracePeriod {
		return gracePeriod - elapsed, nil
	}

	logger.Info("grace period elapsed, evicting slot", "violations", violations)
	if !r.Conf.EnableOversubscriptionReservationEviction {
		logger.Info("eviction disabled — violations detected but eviction skipped (enableOversubscriptionReservationEviction=false)")
		return gracePeriod, nil
	}
	target := selectEvictionTarget(ctx, allReservations, violations)
	if target == nil {
		logger.Info("no evictable slot found — manual intervention required, will retry after grace period")
		return gracePeriod, nil
	}

	if err := evictReservation(ctx, r.Client, target); err != nil {
		r.updateMonitor(host, az, violations) // keep monitor current on error
		return 0, err
	}
	r.Monitor.IncSlotsEvicted(az)

	// Recompute violations without the evicted slot to get an accurate post-eviction picture.
	remaining := make([]v1alpha1.Reservation, 0, len(allReservations)-1)
	for i := range allReservations {
		if allReservations[i].Name != target.Name {
			remaining = append(remaining, allReservations[i])
		}
	}
	if postViolations := computeViolations(remaining, hv); len(postViolations) > 0 {
		logger.Info("host still oversubscribed after eviction", "violations", postViolations)
		r.updateMonitor(host, az, postViolations)
	} else {
		logger.Info("host oversubscription resolved after eviction")
		r.Monitor.ClearHost(host, az)
	}

	return gracePeriod, nil
}

func (r *HostReservationController) updateMonitor(host, az string, violations map[hv1.ResourceName]resource.Quantity) {
	r.Monitor.ClearHost(host, az)
	for rn, excess := range violations {
		r.Monitor.SetOversubscribed(host, az, string(rn), float64(excess.Value()))
	}
}

func (r *HostReservationController) isRateLimited(host string, minInterval time.Duration) (bool, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	last := r.lastCheck[host] // safe on nil map — returns zero time
	if !last.IsZero() {
		if elapsed := time.Since(last); elapsed < minInterval {
			return true, minInterval - elapsed
		}
	}
	return false, 0
}

func (r *HostReservationController) recordCheck(host string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastCheck == nil {
		r.lastCheck = make(map[string]time.Time)
	}
	r.lastCheck[host] = time.Now()
}

func (r *HostReservationController) firstSeenFor(host string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.firstSeen[host] // safe on nil map — returns zero time
}

// getOrSetFirstSeen returns the first-seen time for the host, setting it to now if not yet recorded.
// The second return value is true when the entry was just created.
func (r *HostReservationController) getOrSetFirstSeen(host string) (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t := r.firstSeen[host]; !t.IsZero() {
		return t, false
	}
	if r.firstSeen == nil {
		r.firstSeen = make(map[string]time.Time)
	}
	r.firstSeen[host] = time.Now()
	return r.firstSeen[host], true
}

func (r *HostReservationController) clearFirstSeen(host string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.firstSeen, host) // safe on nil map
}

// SetupWithManager wires the controller into the manager.
// Primary subject: Hypervisor — one reconcile per host, requeue is stable regardless of
// which reservation triggered it.
// Secondary watch: all Reservations mapped to their host via Status.Host — any reservation
// type can affect host capacity (failover slots, VM allocations, etc.), so we watch all.
func (r *HostReservationController) SetupWithManager(mgr ctrl.Manager, mcl *multicluster.Client) error {
	if err := reservations.IndexReservationByHost(context.Background(), mcl); err != nil {
		return fmt.Errorf("failed to set up reservation by host index: %w", err)
	}

	enqueueHost := func(res *v1alpha1.Reservation, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		if host := res.Status.Host; host != "" {
			q.Add(reconcile.Request{NamespacedName: client.ObjectKey{Name: host}})
		}
	}

	reservationToHost := handler.Funcs{
		CreateFunc: func(_ context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueueHost(e.Object.(*v1alpha1.Reservation), q)
		},
		UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueueHost(e.ObjectOld.(*v1alpha1.Reservation), q) // old host — reservation may have moved away
			enqueueHost(e.ObjectNew.(*v1alpha1.Reservation), q)
		},
		DeleteFunc: func(_ context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueueHost(e.Object.(*v1alpha1.Reservation), q)
		},
	}

	bldr := multicluster.BuildController(mcl, mgr)
	var err error
	bldr, err = bldr.WatchesMulticluster(
		&hv1.Hypervisor{},
		&handler.EnqueueRequestForObject{},
		hvCapacityChangePredicate,
	)
	if err != nil {
		return err
	}
	bldr, err = bldr.WatchesMulticluster(
		&v1alpha1.Reservation{},
		reservationToHost,
		reservationHostChangePredicate,
	)
	if err != nil {
		return err
	}
	return bldr.Named("host-reservation").Complete(r)
}

// reservationHostChangePredicate fires only on Reservation changes that can affect which
// co-located VM should fill a slot or the host's over-subscription accounting: the slot moving
// on/off a host (Spec.TargetHost / Status.Host), its requested resources changing, or its
// allocation being filled/freed (Status.CommittedResourceReservation). Annotation-only and
// resourceVersion-only updates are dropped, so the host-local pass's own
// AnnotationCandidateAllocation write does not re-enqueue the host and re-run the AZ scan.
var reservationHostChangePredicate = predicate.Funcs{
	CreateFunc:  func(e event.CreateEvent) bool { _, ok := e.Object.(*v1alpha1.Reservation); return ok },
	DeleteFunc:  func(e event.DeleteEvent) bool { _, ok := e.Object.(*v1alpha1.Reservation); return ok },
	GenericFunc: func(e event.GenericEvent) bool { _, ok := e.Object.(*v1alpha1.Reservation); return ok },
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldRes, ok1 := e.ObjectOld.(*v1alpha1.Reservation)
		newRes, ok2 := e.ObjectNew.(*v1alpha1.Reservation)
		if !ok1 || !ok2 {
			return false
		}
		return oldRes.Spec.TargetHost != newRes.Spec.TargetHost ||
			oldRes.Status.Host != newRes.Status.Host ||
			!reflect.DeepEqual(oldRes.Spec.Resources, newRes.Spec.Resources) ||
			!reflect.DeepEqual(oldRes.Status.CommittedResourceReservation, newRes.Status.CommittedResourceReservation)
	},
}

// computeViolations returns the per-resource excess (positive quantity) for any resource where
// the host is over-subscribed. Returns nil if capacity data is unavailable, empty map if no violation.
func computeViolations(allReservations []v1alpha1.Reservation, hv hv1.Hypervisor) map[hv1.ResourceName]resource.Quantity {
	rep := capacity.NewHostUsageReport(hv, allReservations)
	if rep.Total == nil {
		return nil // no capacity data
	}
	// Only count types that represent real demand on this host's capacity.
	// ReservationTypeFailoverHost is excluded: it blocks Spec.Resources = full host capacity
	// for evacuation and is policed by a dedicated filter — counting it here would make every
	// host with running VMs appear oversubscribed.
	reserved := rep.ReservedTotal(
		v1alpha1.ReservationTypeCommittedResource,
		v1alpha1.ReservationTypeFailover,
		v1alpha1.ReservationTypeInFlight,
	)
	violations := make(map[hv1.ResourceName]resource.Quantity)
	for rn, total := range rep.Total {
		demand := rep.Used[rn].DeepCopy()
		demand.Add(reserved[rn])
		if demand.Cmp(total) > 0 {
			demand.Sub(total)
			violations[rn] = demand
		}
	}
	return violations
}

// selectEvictionTarget picks the least-disruptive slot to evict: prefers the smallest
// unallocated slot (no running VMs, easiest to re-place), falling back to the allocated slot
// with the smallest effectively blocked capacity on violated dimensions.
// In both tiers, slots with a non-zero contribution to violated resources are preferred.
func selectEvictionTarget(
	ctx context.Context,
	allReservations []v1alpha1.Reservation,
	violations map[hv1.ResourceName]resource.Quantity,
) *v1alpha1.Reservation {

	logger := LoggerFromContext(ctx).WithValues("component", "host-reservation")

	// Sort violated resource names for deterministic comparator iteration.
	violatedRNs := make([]hv1.ResourceName, 0, len(violations))
	for rn := range violations {
		violatedRNs = append(violatedRNs, rn)
	}
	sort.Slice(violatedRNs, func(i, j int) bool { return violatedRNs[i] < violatedRNs[j] })

	var unallocated, allocated []*v1alpha1.Reservation
	for i := range allReservations {
		res := &allReservations[i]
		if res.Spec.Type != v1alpha1.ReservationTypeCommittedResource || res.Spec.CommittedResourceReservation == nil {
			continue
		}
		if res.Spec.TargetHost == "" {
			continue // already evicted, pending status cleanup
		}
		if res.Status.CommittedResourceReservation == nil || len(res.Status.CommittedResourceReservation.Allocation) == 0 {
			unallocated = append(unallocated, res)
		} else {
			allocated = append(allocated, res)
		}
	}

	// Sort unallocated: non-zero contribution to violated dims first, then smallest footprint.
	sort.SliceStable(unallocated, func(i, j int) bool {
		return compareResourceMaps(unallocated[i].Spec.Resources, unallocated[j].Spec.Resources, violatedRNs) < 0
	})

	var selectedRes *v1alpha1.Reservation
	if len(unallocated) > 0 {
		selectedRes = unallocated[0]
	}

	if selectedRes == nil && len(allocated) > 0 {
		type allocatedEntry struct {
			res     *v1alpha1.Reservation
			blocked capacity.ResourceMap
		}
		entries := make([]allocatedEntry, len(allocated))
		for i, res := range allocated {
			entries[i] = allocatedEntry{
				res:     res,
				blocked: capacity.ReservationEffectivelyBlockedCapacity(*res),
			}
		}
		// Sort allocated: non-zero blocked capacity on violated dims first, then smallest blocked,
		// fallback to smallest Spec for fully-confirmed slots (blocked = 0).
		sort.SliceStable(entries, func(i, j int) bool {
			if c := compareResourceMaps(entries[i].blocked, entries[j].blocked, violatedRNs); c != 0 {
				return c < 0
			}
			for _, rn := range violatedRNs {
				si, sj := entries[i].res.Spec.Resources[rn], entries[j].res.Spec.Resources[rn]
				if c := si.Cmp(sj); c != 0 {
					return c < 0
				}
			}
			return false
		})
		selectedRes = entries[0].res
	}

	if selectedRes == nil {
		logger.Info("no eviction target found")
		return nil
	}
	// Use effectively blocked capacity (not Spec) to check whether evicting this slot
	// would actually free anything on the violated dimensions.
	// If no candidate contributes (all blocked = 0 for violated dims — e.g. all slots
	// fully confirmed), eviction cannot resolve the overload.
	blockedCap := capacity.ReservationEffectivelyBlockedCapacity(*selectedRes)
	for _, rn := range violatedRNs {
		if q := blockedCap[rn]; !q.IsZero() {
			logger.Info("eviction target selected",
				"reservation", selectedRes.Name,
				"total unallocated slots", len(unallocated),
				"total allocated slots", len(allocated),
				"slot resources", selectedRes.Spec.Resources,
				"violations", violations,
			)
			return selectedRes
		}
	}
	logger.Info("no eviction target can resolve overload — all candidates have zero blocked capacity on violated dimensions",
		"violations", violations,
	)
	return nil
}

// compareResourceMaps is a 3-way comparator over a capacity.ResourceMap for the given
// resource names: non-zero dimensions sort before zero (the slot can actually free
// that resource), then smallest-first within each pass.
func compareResourceMaps(a, b capacity.ResourceMap, rns []hv1.ResourceName) int {
	for _, rn := range rns {
		ai, bi := a[rn], b[rn]
		aiz, biz := ai.IsZero(), bi.IsZero()
		if aiz != biz {
			if !aiz {
				return -1
			}
			return 1
		}
	}
	for _, rn := range rns {
		ai, bi := a[rn], b[rn]
		if c := ai.Cmp(bi); c != 0 {
			return c
		}
	}
	return 0
}

// evictReservation clears Spec.TargetHost. For a confirmed slot the freed capacity is 0
// (running VMs already appear in hv.Status.Allocation); for an unallocated slot it equals
// the full Spec.Resources. Status cleanup is left to the reconcile loop.
func evictReservation(
	ctx context.Context,
	c client.Client,
	res *v1alpha1.Reservation,
) error {

	logger := LoggerFromContext(ctx).WithValues("component", "host-reservation", "reservation", res.Name)

	freed := capacity.ReservationEffectivelyBlockedCapacity(*res)

	old := res.DeepCopy()
	res.Spec.TargetHost = ""
	logger.Info("evicting reservation",
		"freed", freed,
		"previous host", old.Spec.TargetHost,
		"resources", old.Spec.Resources)
	if err := c.Patch(ctx, res, client.MergeFrom(old)); err != nil {
		logger.Error(err, "failed to patch reservation", "reservation", res.Name)
		return fmt.Errorf("failed to patch reservation %s: %w", res.Name, err)
	}
	return nil
}
