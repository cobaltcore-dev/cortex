// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	knowledge "github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
	"github.com/cobaltcore-dev/cortex/pkg/multicluster"
)

const (
	// maxReservingAgeForSlowdown is how long a CR can be continuously in Reserving state
	// before the Reservation watch stops re-enqueuing it. Beyond this point only the
	// RequeueAfter backoff timer drives retries, preventing reservation churn from a broken
	// rollback from flooding the reconcile queue.
	maxReservingAgeForSlowdown = 30 * time.Minute
)

// CommittedResourceController reconciles CommittedResource CRDs and owns all child Reservation CRUD.
type CommittedResourceController struct {
	client.Client
	Scheme  *runtime.Scheme
	Conf    CommittedResourceControllerConfig
	Monitor *CRControllerMonitor
	// VMSource enables PAYG pre-allocation when creating reservation slots. When nil the
	// PAYG scan is skipped and all slots are created via blind scheduler probes.
	VMSource reservations.VMSource
}

func (r *CommittedResourceController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var cr v1alpha1.CommittedResource
	if err := r.Get(ctx, req.NamespacedName, &cr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	ctx = WithNewReconcileID(ctx)
	ctx = reservations.WithRequestID(ctx, req.Name)
	logger := LoggerFromContext(ctx)

	// Timing anchor: shows which generation the cache served when this reconcile fired.
	// Missing for a specific generation means the CR controller never dequeued that gen.
	logger.V(1).Info("reconcile entry", "rv", cr.ResourceVersion, "gen", cr.Generation)

	if !cr.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// Treat time-expired CRs as inactive regardless of Spec.State.
	// The syncer updates State to expired on its own schedule (e.g. hourly); routing directly
	// to reconcileInactive here ensures reservation slots are deleted as soon as EndTime passes.
	if cr.Spec.EndTime != nil && cr.Spec.EndTime.Time.Before(time.Now()) {
		return r.reconcileInactive(ctx, logger, &cr)
	}

	switch cr.Spec.State {
	case v1alpha1.CommitmentStatusPlanned:
		return ctrl.Result{}, r.setNotReady(ctx, &cr, v1alpha1.CommittedResourceReasonPlanned, "commitment is not yet active")
	case v1alpha1.CommitmentStatusPending:
		return r.reconcilePending(ctx, logger, &cr)
	case v1alpha1.CommitmentStatusGuaranteed, v1alpha1.CommitmentStatusConfirmed:
		return r.reconcileCommitted(ctx, logger, &cr)
	case v1alpha1.CommitmentStatusSuperseded, v1alpha1.CommitmentStatusExpired:
		return r.reconcileInactive(ctx, logger, &cr)
	default:
		logger.Info("unknown commitment state, skipping", "state", cr.Spec.State)
		return ctrl.Result{}, nil
	}
}

// reconcilePending handles a confirmation attempt (Limes state: pending).
// If AllowRejection=true (API path), placement failure marks the CR Rejected so the HTTP API
// can report the outcome back to Limes. If AllowRejection=false (syncer path), the controller
// retries with exponential backoff — Limes does not require confirmation for these transitions.
func (r *CommittedResourceController) reconcilePending(ctx context.Context, logger logr.Logger, cr *v1alpha1.CommittedResource) (ctrl.Result, error) {
	logger.V(1).Info("reconciling pending resource",
		"generation", cr.Generation,
		"az", cr.Spec.AvailabilityZone,
		"amount", cr.Spec.Amount.String(),
		"allowRejection", cr.Spec.AllowRejection,
	)
	if cr.Spec.ResourceType == v1alpha1.CommittedResourceTypeCores {
		return r.reconcileArithmeticHeadroom(ctx, cr)
	}
	// If this spec generation was already rejected, don't re-apply.
	// Without this guard the controller oscillates: apply bad spec → delete reservations →
	// Reservation watch re-enqueues → apply bad spec again → loop.
	if isRejectedForGeneration(cr) {
		logger.V(1).Info("spec already rejected for current generation", "generation", cr.Generation)
		return ctrl.Result{}, nil
	}
	// globalArithmetic mode: skip slot creation; use arithmetic headroom check instead.
	if r.ramCapacityMode(cr) == CapacityModeGlobalArithmetic {
		if err := r.deleteChildReservations(ctx, cr); err != nil {
			return ctrl.Result{}, err
		}
		return r.reconcileArithmeticHeadroom(ctx, cr)
	}
	result, applyErr := r.applyReservationState(ctx, logger, cr)
	if applyErr != nil {
		if cr.Spec.AllowRejection {
			logger.Error(applyErr, "pending commitment placement failed, rejecting")
			if rollbackErr := r.deleteChildReservations(ctx, cr); rollbackErr != nil {
				return ctrl.Result{}, rollbackErr
			}
			return ctrl.Result{}, r.setNotReady(ctx, cr, v1alpha1.CommittedResourceReasonRejected, applyErr.Error())
		}
		delay := r.retryDelay(cr)
		logger.Error(applyErr, "pending commitment placement failed, will retry", "requeueAfter", delay)
		if setErr := r.setNotReadyRetry(ctx, cr, applyErr.Error()); setErr != nil {
			logger.V(1).Info("status update failed after placement error, will be corrected on next reconcile", "err", setErr)
		}
		// Return nil so controller-runtime honours RequeueAfter. Returning the status-update
		// error would cause controller-runtime to ignore RequeueAfter and use exponential backoff.
		return ctrl.Result{RequeueAfter: delay}, nil
	}
	allReady, anyFailed, readySlots, allocatedMB, failReason, firstSlotReason, failedSlots, err := r.checkChildReservationStatus(ctx, cr, result.TotalSlots)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Update Scheduling status to reflect current slot placement state.
	// Only patch when ReadySlots, TotalSlots, or UsedResources actually changed to avoid a reconcile storm.
	{
		now := metav1.Now()
		schedOld := cr.DeepCopy()
		if cr.Status.Scheduling == nil {
			cr.Status.Scheduling = &v1alpha1.SchedulingStatus{}
		}
		cr.Status.Scheduling.ReadySlots = int32(readySlots)        //nolint:gosec
		cr.Status.Scheduling.TotalSlots = int32(result.TotalSlots) //nolint:gosec
		if allocatedMB > 0 {
			if cr.Status.Scheduling.UsedResources == nil {
				cr.Status.Scheduling.UsedResources = make(map[string]resource.Quantity)
			}
			cr.Status.Scheduling.UsedResources["memory"] = mbToQuantity(allocatedMB)
		}
		prev := schedOld.Status.Scheduling
		if prev == nil ||
			prev.ReadySlots != cr.Status.Scheduling.ReadySlots ||
			prev.TotalSlots != cr.Status.Scheduling.TotalSlots ||
			!equality.Semantic.DeepEqual(prev.UsedResources, cr.Status.Scheduling.UsedResources) {
			cr.Status.Scheduling.LastReconcileAt = &now
			cr.Status.StatusSummary = computeStatusSummary(cr.Spec, cr.Status, now.Time)
			logger.V(1).Info("scheduling status changed, patching", "readySlots", readySlots, "totalSlots", result.TotalSlots, "allocatedMB", allocatedMB)
			if patchErr := r.Status().Patch(ctx, cr, client.MergeFrom(schedOld)); patchErr != nil {
				logger.V(1).Info("failed to patch scheduling status", "err", patchErr)
			}
		}
	}
	if anyFailed {
		if cr.Spec.AllowRejection {
			logger.Info("pending commitment rejected: reservation placement failed", "reason", failReason, "firstSlotReason", firstSlotReason, "slotsReady", readySlots, "slotsTotal", result.TotalSlots, "failedSlots", failedSlots)
			if rollbackErr := r.deleteChildReservations(ctx, cr); rollbackErr != nil {
				return ctrl.Result{}, rollbackErr
			}
			// TODO: if firstSlotReason == "NoHostsFound", consider retrying with a smaller slot size before rejecting.
			return ctrl.Result{}, r.setNotReady(ctx, cr, v1alpha1.CommittedResourceReasonRejected, failReason)
		}
		delay := r.retryDelay(cr)
		logger.Info("pending commitment placement failed, will retry", "reason", failReason, "firstSlotReason", firstSlotReason, "slotsReady", readySlots, "slotsTotal", result.TotalSlots, "failedSlots", failedSlots, "requeueAfter", delay)
		if setErr := r.setNotReadyRetry(ctx, cr, failReason); setErr != nil {
			logger.V(1).Info("status update failed after placement failure, will be corrected on next reconcile", "err", setErr)
		}
		// Return nil so controller-runtime honours RequeueAfter. Returning the status-update
		// error would cause controller-runtime to ignore RequeueAfter and use exponential backoff.
		return ctrl.Result{RequeueAfter: delay}, nil
	}
	if !allReady {
		// Reservation controller hasn't processed all slots yet; Reservation watch will re-enqueue.
		// Reset the retry timer: applyReservationState just succeeded, so the watch suppression
		// gate should not fire while we wait for slots to become ready.
		// Fallback requeue: in case the watch event is missed,
		// re-check after 3s rather than waiting for the full watch timeout.
		if err := r.patchNotReady(ctx, cr, v1alpha1.CommittedResourceReasonReserving, "waiting for reservation placement", true); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 3 * time.Second}, nil
	}
	initialGen := cr.Generation
	if err := r.setAccepted(ctx, cr); err != nil {
		return ctrl.Result{}, err
	}
	var latest v1alpha1.CommittedResource
	if err := r.Get(ctx, client.ObjectKeyFromObject(cr), &latest); err != nil {
		logger.V(1).Info("re-Get after accept failed, requeueing", "err", err)
		return ctrl.Result{RequeueAfter: 1 * time.Second}, nil
	}
	if latest.Generation > initialGen {
		logger.V(1).Info("generation advanced during reconcile, requeueing",
			"processedGen", initialGen,
			"latestGen", latest.Generation,
		)
		return ctrl.Result{RequeueAfter: 1 * time.Second}, nil
	}
	return ctrl.Result{}, nil
}

// TODO (#790): after reservation allocation changes (#787/#790), react here with a global view:
// resize/merge/recreate reservation slots and remap PAYG VMs onto available capacity.
func (r *CommittedResourceController) reconcileCommitted(ctx context.Context, logger logr.Logger, cr *v1alpha1.CommittedResource) (ctrl.Result, error) {
	logger.V(1).Info("reconciling committed resource",
		"generation", cr.Generation,
		"az", cr.Spec.AvailabilityZone,
		"amount", cr.Spec.Amount.String(),
		"allowRejection", cr.Spec.AllowRejection,
	)
	if cr.Spec.ResourceType == v1alpha1.CommittedResourceTypeCores {
		return r.reconcileArithmeticHeadroom(ctx, cr)
	}
	// If this spec generation was already rejected, maintain rollback state without re-applying.
	// Without this guard the controller oscillates: apply bad spec → rollback →
	// Reservation watch re-enqueues → apply bad spec again → loop.
	if isRejectedForGeneration(cr) {
		return r.handleRejectedGeneration(ctx, logger, cr)
	}
	// globalArithmetic mode: skip slot creation; use arithmetic headroom check instead.
	if r.ramCapacityMode(cr) == CapacityModeGlobalArithmetic {
		if err := r.deleteChildReservations(ctx, cr); err != nil {
			return ctrl.Result{}, err
		}
		return r.reconcileArithmeticHeadroom(ctx, cr)
	}
	// Spec errors are permanent regardless of AllowRejection — a bad spec won't fix itself.
	if _, err := FromCommittedResource(*cr); err != nil {
		logger.Error(err, "invalid commitment spec, rejecting")
		return ctrl.Result{}, r.setNotReady(ctx, cr, v1alpha1.CommittedResourceReasonRejected, err.Error())
	}
	result, applyErr := r.applyReservationState(ctx, logger, cr)
	if applyErr != nil {
		if cr.Spec.AllowRejection {
			logger.Error(applyErr, "committed placement failed, rolling back to accepted spec")
			if rollbackErr := r.rollbackToAccepted(ctx, logger, cr); rollbackErr != nil {
				return ctrl.Result{}, rollbackErr
			}
			return ctrl.Result{}, r.setNotReady(ctx, cr, v1alpha1.CommittedResourceReasonRejected, applyErr.Error())
		}
		delay := r.retryDelay(cr)
		logger.Error(applyErr, "committed placement incomplete, will retry", "requeueAfter", delay)
		if setErr := r.setNotReadyRetry(ctx, cr, applyErr.Error()); setErr != nil {
			logger.V(1).Info("status update failed after placement error, will be corrected on next reconcile", "err", setErr)
		}
		// Return nil so controller-runtime honours RequeueAfter. Returning the status-update
		// error would cause controller-runtime to ignore RequeueAfter and use exponential backoff.
		return ctrl.Result{RequeueAfter: delay}, nil
	}
	allReady, anyFailed, readySlots, allocatedMB, failReason, firstSlotReason, failedSlots, err := r.checkChildReservationStatus(ctx, cr, result.TotalSlots)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Update Scheduling status to reflect current slot placement state.
	{
		now := metav1.Now()
		schedOld := cr.DeepCopy()
		if cr.Status.Scheduling == nil {
			cr.Status.Scheduling = &v1alpha1.SchedulingStatus{}
		}
		cr.Status.Scheduling.ReadySlots = int32(readySlots)        //nolint:gosec
		cr.Status.Scheduling.TotalSlots = int32(result.TotalSlots) //nolint:gosec
		if allocatedMB > 0 {
			if cr.Status.Scheduling.UsedResources == nil {
				cr.Status.Scheduling.UsedResources = make(map[string]resource.Quantity)
			}
			cr.Status.Scheduling.UsedResources["memory"] = mbToQuantity(allocatedMB)
		}
		prev := schedOld.Status.Scheduling
		if prev == nil ||
			prev.ReadySlots != cr.Status.Scheduling.ReadySlots ||
			prev.TotalSlots != cr.Status.Scheduling.TotalSlots ||
			!equality.Semantic.DeepEqual(prev.UsedResources, cr.Status.Scheduling.UsedResources) {
			cr.Status.Scheduling.LastReconcileAt = &now
			cr.Status.StatusSummary = computeStatusSummary(cr.Spec, cr.Status, now.Time)
			logger.V(1).Info("scheduling status changed, patching", "readySlots", readySlots, "totalSlots", result.TotalSlots, "allocatedMB", allocatedMB)
			if patchErr := r.Status().Patch(ctx, cr, client.MergeFrom(schedOld)); patchErr != nil {
				logger.V(1).Info("failed to patch scheduling status", "err", patchErr)
			}
		}
	}
	if anyFailed {
		if cr.Spec.AllowRejection {
			logger.Info("committed placement failed, rolling back to accepted spec", "reason", failReason, "firstSlotReason", firstSlotReason, "slotsReady", readySlots, "slotsTotal", result.TotalSlots, "failedSlots", failedSlots)
			if rollbackErr := r.rollbackToAccepted(ctx, logger, cr); rollbackErr != nil {
				return ctrl.Result{}, rollbackErr
			}
			return ctrl.Result{}, r.setNotReady(ctx, cr, v1alpha1.CommittedResourceReasonRejected, failReason)
		}
		delay := r.retryDelay(cr)
		logger.Info("committed placement failed, will retry", "reason", failReason, "firstSlotReason", firstSlotReason, "slotsReady", readySlots, "slotsTotal", result.TotalSlots, "failedSlots", failedSlots, "requeueAfter", delay)
		if setErr := r.setNotReadyRetry(ctx, cr, failReason); setErr != nil {
			logger.V(1).Info("status update failed after placement failure, will be corrected on next reconcile", "err", setErr)
		}
		return ctrl.Result{RequeueAfter: delay}, nil
	}
	if !allReady {
		// Reservation controller hasn't processed all slots yet; Reservation watch will re-enqueue.
		// Fallback requeue: in case the watch event is missed, re-check after 3s.
		if err := r.patchNotReady(ctx, cr, v1alpha1.CommittedResourceReasonReserving, "waiting for reservation placement", true); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 3 * time.Second}, nil
	}
	// setAccepted mutates cr in-place via the Patch response (server returns the latest object,
	// which may already carry a newer generation from a concurrent spec write).
	// Capture initialGen before the mutation so the comparison below is correct.
	initialGen := cr.Generation
	if err := r.setAccepted(ctx, cr); err != nil {
		return ctrl.Result{}, err
	}
	var latest v1alpha1.CommittedResource
	if err := r.Get(ctx, client.ObjectKeyFromObject(cr), &latest); err != nil {
		logger.V(1).Info("re-Get after accept failed, requeueing", "err", err)
		return ctrl.Result{RequeueAfter: 1 * time.Second}, nil
	}
	if latest.Generation > initialGen {
		logger.V(1).Info("generation advanced during reconcile, requeueing",
			"processedGen", initialGen,
			"latestGen", latest.Generation,
		)
		return ctrl.Result{RequeueAfter: 1 * time.Second}, nil
	}
	// run allocation improvement pass on the confirmed CR's slot set
	if r.VMSource != nil && r.Conf.AllocationImprovementInterval.Duration > 0 {
		interval := r.Conf.AllocationImprovementInterval.Duration
		if latest.Status.LastAllocationImprovementAt != nil {
			if elapsed := time.Since(latest.Status.LastAllocationImprovementAt.Time); elapsed < interval {
				remaining := interval - elapsed
				logger.V(2).Info("allocation improvement pass skipped (cooldown)", "remaining", remaining)
				return ctrl.Result{RequeueAfter: remaining}, nil
			}
		}
		now := metav1.Now()
		old := latest.DeepCopy()
		latest.Status.LastAllocationImprovementAt = &now
		if patchErr := r.Status().Patch(ctx, &latest, client.MergeFrom(old)); patchErr != nil {
			logger.Error(patchErr, "failed to patch LastAllocationImprovementAt")
		}
		totalAllocMB, improveErr := improveSlotAllocations(ctx, &latest, r.Client, r.Scheme, r.VMSource, logger)
		if improveErr != nil {
			// Non-fatal: improvement pass failure should not prevent the CR from staying Accepted.
			logger.Error(improveErr, "allocation improvement pass failed")
		}
		// Update UsedResources with total allocated memory from the improvement pass.
		{
			schedOld := latest.DeepCopy()
			if latest.Status.Scheduling == nil {
				latest.Status.Scheduling = &v1alpha1.SchedulingStatus{}
			}
			if latest.Status.Scheduling.UsedResources == nil {
				latest.Status.Scheduling.UsedResources = make(map[string]resource.Quantity)
			}
			newQ := mbToQuantity(totalAllocMB)
			if prev, ok := latest.Status.Scheduling.UsedResources["memory"]; !ok || !prev.Equal(newQ) {
				latest.Status.Scheduling.UsedResources["memory"] = newQ
				latest.Status.StatusSummary = computeStatusSummary(latest.Spec, latest.Status, time.Now())
				logger.V(1).Info("scheduling usedResources changed after improvement pass, patching", "allocatedMB", totalAllocMB)
				if patchErr := r.Status().Patch(ctx, &latest, client.MergeFrom(schedOld)); patchErr != nil {
					logger.Error(patchErr, "failed to patch UsedResources in scheduling status")
				}
			}
		}
	}
	return ctrl.Result{}, nil
}

// handleRejectedGeneration handles the case where isRejectedForGeneration(cr) is true.
// If the current spec matches AcceptedSpec, attempts spurious-rejection recovery: applies the
// spec and checks child slots. On success, calls setAccepted. On failure or if slots are
// not yet ready, requeues. If specs differ, the rejection is genuine: maintains rollback state.
func (r *CommittedResourceController) handleRejectedGeneration(ctx context.Context, logger logr.Logger, cr *v1alpha1.CommittedResource) (ctrl.Result, error) {
	// globalArithmetic mode: slot-based recovery and rollback are not applicable.
	// The CR stays rejected for the current generation; a new generation triggers re-evaluation.
	if r.ramCapacityMode(cr) == CapacityModeGlobalArithmetic {
		logger.V(1).Info("spec already rejected for current generation (globalArithmetic)", "generation", cr.Generation)
		return ctrl.Result{}, nil
	}
	// Recovery: if the current spec matches the accepted spec, the rejection was
	// spurious (e.g. transient host failure). Check if slots have since recovered.
	// Only safe when specs match — if they differ, the rejection was genuine (bad new spec)
	// and calling setAccepted would re-expose the current bad spec on the next reconcile.
	if cr.Status.AcceptedSpec != nil && equality.Semantic.DeepEqual(cr.Spec, *cr.Status.AcceptedSpec) {
		result, applyErr := r.applyReservationState(ctx, logger, cr)
		if applyErr != nil {
			logger.V(1).Info("spurious-rejection recovery: apply failed, will retry", "err", applyErr)
		} else {
			allReady, anyFailed, _, _, _, _, _, checkErr := r.checkChildReservationStatus(ctx, cr, result.TotalSlots)
			if checkErr == nil && allReady && !anyFailed {
				logger.Info("recovered from spurious rejection: all slots ready", "generation", cr.Generation)
				initialGen := cr.Generation
				if err := r.setAccepted(ctx, cr); err != nil {
					return ctrl.Result{}, err
				}
				var latest v1alpha1.CommittedResource
				if err := r.Get(ctx, client.ObjectKeyFromObject(cr), &latest); err != nil {
					logger.V(1).Info("re-Get after accept failed, requeueing", "err", err)
					return ctrl.Result{RequeueAfter: 1 * time.Second}, nil
				}
				if latest.Generation > initialGen {
					logger.V(1).Info("generation advanced during reconcile, requeueing",
						"processedGen", initialGen,
						"latestGen", latest.Generation,
					)
					return ctrl.Result{RequeueAfter: 1 * time.Second}, nil
				}
				return ctrl.Result{}, nil
			}
			if checkErr != nil {
				logger.V(1).Info("spurious-rejection recovery: slot check failed, will retry", "err", checkErr)
			}
		}
		// Slots exist but are not all ready yet. No need to re-apply the same accepted spec;
		// requeue and wait for the reservation controller to complete placement.
		return ctrl.Result{RequeueAfter: r.retryDelay(cr)}, nil
	}
	logger.V(1).Info("spec already rejected for current generation, maintaining rollback state", "generation", cr.Generation)
	return ctrl.Result{}, r.rollbackToAccepted(ctx, logger, cr)
}

// reconcileArithmeticHeadroom handles acceptance of commitments using arithmetic headroom checks.
// No Reservation CRDs are created; instead it reads the flavor group's total capacity
// for the resource type from the FlavorGroupCapacity CRD and sums already-accepted CRs
// for the same (flavorGroup, AZ) to check whether sufficient headroom exists.
// Used for Cores and for RAM with globalArithmetic capacity mode.
func (r *CommittedResourceController) reconcileArithmeticHeadroom(ctx context.Context, cr *v1alpha1.CommittedResource) (ctrl.Result, error) {
	logger := LoggerFromContext(ctx)
	if isRejectedForGeneration(cr) {
		logger.V(1).Info("spec already rejected for current generation", "generation", cr.Generation)
		return ctrl.Result{}, nil
	}

	resourceType := cr.Spec.ResourceType
	capacityKey := string(resourceType)

	// Find the FlavorGroupCapacity CRD for this (flavorGroup, AZ).
	var capacityList v1alpha1.FlavorGroupCapacityList
	if err := r.List(ctx, &capacityList); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list FlavorGroupCapacity CRDs: %w", err)
	}
	var fgCap *v1alpha1.FlavorGroupCapacity
	for i := range capacityList.Items {
		c := &capacityList.Items[i]
		if c.Spec.FlavorGroup == cr.Spec.FlavorGroupName && c.Spec.AvailabilityZone == cr.Spec.AvailabilityZone {
			fgCap = c
			break
		}
	}
	if fgCap == nil {
		// Capacity controller hasn't run yet for this group/AZ — retry.
		// For API-originated CRs (AllowRejection=true) the caller is polling synchronously, so
		// use a short delay to stay within WatchTimeout. For the syncer path use exponential backoff.
		delay := r.retryDelay(cr)
		if cr.Spec.AllowRejection {
			delay = 1 * time.Second
		}
		logger.V(1).Info("FlavorGroupCapacity CRD not found, will retry", "requeueAfter", delay)
		return ctrl.Result{RequeueAfter: delay}, r.setNotReadyRetry(ctx, cr, "waiting for capacity data")
	}

	totalQty, ok := fgCap.Status.TotalCapacity[capacityKey]
	if !ok {
		// Key absent means the capacity controller hasn't successfully probed yet.
		// Same short/long delay split as above.
		delay := r.retryDelay(cr)
		if cr.Spec.AllowRejection {
			delay = 1 * time.Second
		}
		logger.V(1).Info("resource capacity not yet populated in FlavorGroupCapacity CRD, will retry", "resourceType", resourceType, "requeueAfter", delay)
		return ctrl.Result{RequeueAfter: delay}, r.setNotReadyRetry(ctx, cr, fmt.Sprintf("waiting for %s capacity data", capacityKey))
	}
	// Key present (even if zero): the capacity controller has run and this is the actual capacity.
	total := totalQty.Value()

	// Sum capacity already accepted for this (flavorGroup, AZ), excluding this CR.
	var alreadyCommitted int64
	var crList v1alpha1.CommittedResourceList
	if err := r.List(ctx, &crList); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list CommittedResources: %w", err)
	}
	for _, other := range crList.Items {
		if other.Spec.CommitmentUUID == cr.Spec.CommitmentUUID {
			continue
		}
		if other.Spec.ResourceType != resourceType {
			continue
		}
		if other.Spec.FlavorGroupName != cr.Spec.FlavorGroupName || other.Spec.AvailabilityZone != cr.Spec.AvailabilityZone {
			continue
		}
		if !other.IsActive() {
			continue
		}
		if other.Status.AcceptedSpec == nil {
			continue
		}
		alreadyCommitted += other.Status.AcceptedSpec.Amount.Value()
	}

	requested := cr.Spec.Amount.Value()
	headroom := total - alreadyCommitted
	logger.V(1).Info("headroom check",
		"resourceType", resourceType,
		"total", total,
		"committed", alreadyCommitted,
		"requested", requested,
		"headroom", headroom,
	)

	if headroom < requested {
		reason := fmt.Sprintf("insufficient %s capacity: %d available, %d requested", capacityKey, headroom, requested)
		if cr.Spec.AllowRejection {
			logger.Info("commitment rejected", "reason", reason)
			return ctrl.Result{}, r.setNotReady(ctx, cr, v1alpha1.CommittedResourceReasonRejected, reason)
		}
		delay := r.retryDelay(cr)
		logger.Info("headroom insufficient, will retry", "reason", reason, "requeueAfter", delay)
		return ctrl.Result{RequeueAfter: delay}, r.setNotReadyRetry(ctx, cr, reason)
	}

	logger.Info("commitment accepted", "generation", cr.Generation, "resourceType", resourceType, "amount", requested)
	initialGen := cr.Generation
	if err := r.setAccepted(ctx, cr); err != nil {
		return ctrl.Result{}, err
	}
	var latest v1alpha1.CommittedResource
	if err := r.Get(ctx, client.ObjectKeyFromObject(cr), &latest); err != nil {
		logger.V(1).Info("re-Get after accept failed, requeueing", "err", err)
		return ctrl.Result{RequeueAfter: 1 * time.Second}, nil
	}
	if latest.Generation > initialGen {
		logger.V(1).Info("generation advanced during reconcile, requeueing",
			"processedGen", initialGen,
			"latestGen", latest.Generation,
		)
		return ctrl.Result{RequeueAfter: 1 * time.Second}, nil
	}
	return ctrl.Result{}, nil
}

// ramCapacityMode returns the capacity mode configured for the RAM resource of the given
// CR's flavor group. Returns CapacityModeGlobalArithmetic only when explicitly configured;
// all other values (including empty string) return CapacityModeReservationSlots.
func (r *CommittedResourceController) ramCapacityMode(cr *v1alpha1.CommittedResource) string {
	cfg := ResourceConfigForGroup(r.Conf.FlavorGroupResourceConfig, cr.Spec.FlavorGroupName)
	if cfg.RAM.CapacityMode == CapacityModeGlobalArithmetic {
		return CapacityModeGlobalArithmetic
	}
	return CapacityModeReservationSlots
}

func (r *CommittedResourceController) applyReservationState(ctx context.Context, logger logr.Logger, cr *v1alpha1.CommittedResource) (*ApplyResult, error) {
	flavorGroups, err := knowledge.GetAllFlavorGroups(ctx, r.Client, nil)
	if err != nil {
		return nil, fmt.Errorf("flavor knowledge not ready: %w", err)
	}

	state, err := FromCommittedResource(*cr)
	if err != nil {
		return nil, fmt.Errorf("invalid commitment spec: %w", err)
	}
	state.NamePrefix = cr.Name + "-"
	state.CreatorRequestID = reservations.GlobalRequestIDFromContext(ctx)
	maxSlots := 0
	if cr.Spec.AllowRejection {
		maxSlots = r.Conf.MaxSlotsPerCommitment
	}
	mgr := NewReservationManager(r.Client, ReservationManagerConfig{
		SlotCreationDelay:       r.Conf.SlotCreationDelay.Duration,
		MaxSlots:                maxSlots,
		EnablePaygPreAllocation: r.Conf.EnablePaygPreAllocation,
		VMSource:                r.VMSource,
		NoHostsFoundTTL:         r.Conf.NoHostsFoundTTL.Duration,
		OwnerObject:             cr,
	})
	result, err := mgr.ApplyCommitmentState(ctx, logger, state, flavorGroups, "committed-resource-controller")
	if err != nil {
		var limitErr *SlotLimitExceededError
		if errors.As(err, &limitErr) && r.Monitor != nil {
			r.Monitor.RecordSlotLimitRejection(cr.Spec.FlavorGroupName, cr.Spec.AvailabilityZone)
		}
		return nil, err
	}
	logger.V(1).Info("commitment state applied", "created", result.Created, "deleted", result.Deleted, "repaired", result.Repaired)
	return result, nil
}

// checkChildReservationStatus inspects the Ready conditions of all child Reservations for cr.
// Returns allReady=true when every child has Ready=True.
// Returns anyFailed=true when any child has Ready=False for the current generation.
// Returns allReady=false, anyFailed=false when some children have no condition yet (placement pending).
// failReason includes a slot count when more than one slot failed.
// failedSlots lists the names of all failing reservation slots for log context.
// TODO (#789) the CRC reconciler (#779) gates AwaitingScheduling→Accepted on
// cond.ObservedGeneration == res.Generation; ensure this check stays consistent with that gate.
func (r *CommittedResourceController) checkChildReservationStatus(ctx context.Context, cr *v1alpha1.CommittedResource, expectedSlots int) (allReady, anyFailed bool, readySlots int, allocatedMB uint64, failReason, firstFailMessage string, failedSlots []string, err error) {
	var list v1alpha1.ReservationList
	if err := r.List(ctx, &list,
		client.MatchingLabels{v1alpha1.LabelReservationType: v1alpha1.ReservationTypeLabelCommittedResource},
		client.MatchingFields{idxReservationByCommitmentUUID: cr.Spec.CommitmentUUID},
	); err != nil {
		return false, false, 0, 0, "", "", nil, fmt.Errorf("failed to list reservations: %w", err)
	}

	// Cache hasn't caught up yet; Reservation watch will re-enqueue.
	if len(list.Items) < expectedSlots {
		return false, false, 0, 0, "", "", nil, nil
	}

	// Single pass: count ready slots and detect failures for the current generation.
	// A Ready=False condition from a previous generation means the reservation controller
	// hasn't reprocessed this slot yet; treat it as still-pending, not as a current failure.
	// Failures take priority over pending: if anyFailed is true we return that even if
	// other slots are still pending.
	allReady = true
	for _, res := range list.Items {
		cond := meta.FindStatusCondition(res.Status.Conditions, v1alpha1.ReservationConditionReady)
		condObsGen := int64(0)
		if cond != nil {
			condObsGen = cond.ObservedGeneration
		}
		ctrl.LoggerFrom(ctx).V(1).Info("checkChildReservationStatus slot",
			"slot", res.Name,
			"rv", res.ResourceVersion,
			"resGen", res.Generation,
			"condObsGen", condObsGen,
			"genMatch", condObsGen == res.Generation,
		)
		if cond == nil || cond.ObservedGeneration != res.Generation {
			// Reservation controller hasn't processed the current generation yet.
			// The Reservation watch in SetupWithManager re-enqueues this CR when the
			// reservation status changes; the RequeueAfter is the fallback.
			allReady = false
			continue
		}
		if cond.Status == metav1.ConditionUnknown {
			allReady = false
			continue
		}
		if cond.Status == metav1.ConditionFalse {
			if firstFailMessage == "" {
				firstFailMessage = cond.Message
			}
			failedSlots = append(failedSlots, res.Name)
			anyFailed = true
			allReady = false
		} else {
			readySlots++
		}
		if crr := res.Status.CommittedResourceReservation; crr != nil {
			for _, alloc := range crr.Allocation {
				if q, ok := alloc.Resources["memory"]; ok {
					allocatedMB += uint64(q.Value()) / (1024 * 1024) //nolint:gosec
				}
			}
		}
	}
	if anyFailed {
		failReason = fmt.Sprintf("insufficient capacity: %d/%d reservation slots could be placed", readySlots, expectedSlots)
		return false, true, readySlots, allocatedMB, failReason, firstFailMessage, failedSlots, nil
	}
	return allReady, false, readySlots, allocatedMB, "", "", nil, nil
}

func (r *CommittedResourceController) setAccepted(ctx context.Context, cr *v1alpha1.CommittedResource) error {
	// Skip the patch when the CR is already accepted for the current generation.
	// Without this guard, every reconcile writes a new AcceptedAt timestamp and a
	// time-varying StatusSummary, triggering the self-watch and causing a reconcile storm.
	cond := meta.FindStatusCondition(cr.Status.Conditions, v1alpha1.CommittedResourceConditionReady)
	if cond != nil &&
		cond.Status == metav1.ConditionTrue &&
		cond.Reason == v1alpha1.CommittedResourceReasonAccepted &&
		cond.ObservedGeneration == cr.Generation {
		return nil
	}
	now := metav1.Now()
	old := cr.DeepCopy()
	specCopy := cr.Spec.DeepCopy()
	cr.Status.AcceptedSpec = specCopy
	cr.Status.AcceptedAt = &now
	meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.CommittedResourceConditionReady,
		Status:             metav1.ConditionTrue,
		Reason:             v1alpha1.CommittedResourceReasonAccepted,
		Message:            "commitment successfully reserved",
		LastTransitionTime: now,
		ObservedGeneration: cr.Generation,
	})
	cr.Status.StatusSummary = computeStatusSummary(cr.Spec, cr.Status, now.Time)
	if err := r.Status().Patch(ctx, cr, client.MergeFrom(old)); err != nil {
		return client.IgnoreNotFound(err)
	}
	LoggerFromContext(ctx).Info("committed resource accepted", "generation", cr.Generation, "amount", cr.Spec.Amount.String())
	return nil
}

func (r *CommittedResourceController) reconcileInactive(ctx context.Context, logger logr.Logger, cr *v1alpha1.CommittedResource) (ctrl.Result, error) {
	if err := r.deleteChildReservations(ctx, cr); err != nil {
		return ctrl.Result{}, err
	}
	logger.Info("commitment inactive, child reservations removed", "state", cr.Spec.State)
	return ctrl.Result{}, r.setNotReady(ctx, cr, string(cr.Spec.State), "commitment is no longer active")
}

// deleteChildReservations deletes all Reservation CRDs owned by this CommittedResource,
// identified by matching CommitmentUUID in the reservation spec.
func (r *CommittedResourceController) deleteChildReservations(ctx context.Context, cr *v1alpha1.CommittedResource) error {
	return DeleteChildReservations(ctx, r.Client, cr)
}

// DeleteChildReservations deletes all Reservation CRDs belonging to cr, matched by CommitmentUUID.
// Called both by the controller on inactive/rollback transitions and by the API handler on CR deletion.
func DeleteChildReservations(ctx context.Context, k8sClient client.Client, cr *v1alpha1.CommittedResource) error {
	var list v1alpha1.ReservationList
	if err := k8sClient.List(ctx, &list,
		client.MatchingLabels{v1alpha1.LabelReservationType: v1alpha1.ReservationTypeLabelCommittedResource},
		client.MatchingFields{idxReservationByCommitmentUUID: cr.Spec.CommitmentUUID},
	); err != nil {
		return fmt.Errorf("failed to list reservations: %w", err)
	}
	for i := range list.Items {
		res := &list.Items[i]
		if err := k8sClient.Delete(ctx, res); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed to delete reservation %s: %w", res.Name, err)
		}
	}
	return nil
}

// rollbackToAccepted restores child Reservations to match Status.AcceptedSpec.
// AcceptedSpec is a full snapshot of the spec at the last successful reconcile, so rollback always
// targets the correct AZ, amount, project, domain — even when the current spec has been mutated.
// If AcceptedSpec is nil (CR was never accepted), all child Reservations are deleted.
// TODO (#789) remove once status.acceptedSpec is dropped (after #785+#786 land; spec written only by committed CRCs)
func (r *CommittedResourceController) rollbackToAccepted(ctx context.Context, logger logr.Logger, cr *v1alpha1.CommittedResource) error {
	if cr.Status.AcceptedSpec == nil {
		return r.deleteChildReservations(ctx, cr)
	}
	flavorGroups, err := knowledge.GetAllFlavorGroups(ctx, r.Client, nil)
	if err != nil {
		// Can't compute the rollback target — fall back to full delete rather than leaving
		// a partial state that's inconsistent with the unknown accepted state.
		logger.Error(err, "flavor knowledge unavailable during rollback, deleting all child reservations")
		return r.deleteChildReservations(ctx, cr)
	}

	var state *CommitmentState
	// Use the full accepted spec snapshot: ensures rollback targets the exact previously-accepted
	// placement (AZ, amount, project, domain) even if the current spec has been mutated.
	tempCR := v1alpha1.CommittedResource{Spec: *cr.Status.AcceptedSpec}
	state, err = FromCommittedResource(tempCR)
	if err != nil {
		logger.Error(err, "invalid spec during rollback, deleting all child reservations")
		return r.deleteChildReservations(ctx, cr)
	}
	state.NamePrefix = cr.Name + "-"
	state.CreatorRequestID = reservations.GlobalRequestIDFromContext(ctx)
	rollbackMgr := NewReservationManager(r.Client, ReservationManagerConfig{
		EnablePaygPreAllocation: r.Conf.EnablePaygPreAllocation,
		VMSource:                r.VMSource,
		OwnerObject:             cr,
	})
	if _, err := rollbackMgr.ApplyCommitmentState(ctx, logger, state, flavorGroups, "committed-resource-controller-rollback"); err != nil {
		return fmt.Errorf("rollback apply failed: %w", err)
	}
	return nil
}

// isRejectedForGeneration returns true when the CR's Ready condition is already Rejected
// for the current spec generation. Used to short-circuit re-applying a spec that was
// already tried and rejected in a previous reconcile cycle.
func isRejectedForGeneration(cr *v1alpha1.CommittedResource) bool {
	cond := meta.FindStatusCondition(cr.Status.Conditions, v1alpha1.CommittedResourceConditionReady)
	return cond != nil &&
		cond.Status == metav1.ConditionFalse &&
		cond.Reason == v1alpha1.CommittedResourceReasonRejected &&
		cond.ObservedGeneration == cr.Generation
}

// retryDelay computes an exponential backoff interval for the AllowRejection=false retry paths.
// The exponent is derived from the time already spent in Reserving state: each doubling period
// advances one step, giving the same base→2*base→4*base→… sequence as a counter would, but
// without storing a raw count in status.
// The delay is capped at MaxRequeueInterval.
func (r *CommittedResourceController) retryDelay(cr *v1alpha1.CommittedResource) time.Duration {
	base := r.Conf.RequeueIntervalRetry.Duration
	cond := meta.FindStatusCondition(cr.Status.Conditions, v1alpha1.CommittedResourceConditionReady)
	if cond == nil || cond.Reason != v1alpha1.CommittedResourceReasonReserving {
		return base
	}
	elapsed := time.Since(cond.LastTransitionTime.Time)
	var exp uint
	for step := base; elapsed >= step && exp < 6; exp++ {
		step *= 2
	}
	delay := base * time.Duration(uint64(1)<<exp) //nolint:gosec // exp is bounded to [0,6]
	if maxDelay := r.Conf.MaxRequeueInterval.Duration; maxDelay > 0 && delay > maxDelay {
		return maxDelay
	}
	return delay
}

// setNotReady patches Ready=False on CommittedResource status.
func (r *CommittedResourceController) setNotReady(ctx context.Context, cr *v1alpha1.CommittedResource, reason, message string) error {
	return r.patchNotReady(ctx, cr, reason, message, false)
}

// setNotReadyRetry patches Ready=False/Reserving for the AllowRejection=false retry paths.
// The retry timer is not reset so that the elapsed time in Reserving state continues to
// drive the exponential backoff in retryDelay.
func (r *CommittedResourceController) setNotReadyRetry(ctx context.Context, cr *v1alpha1.CommittedResource, message string) error {
	return r.patchNotReady(ctx, cr, v1alpha1.CommittedResourceReasonReserving, message, false)
}

// patchNotReady patches Ready=False with reason/message.
// resetTimer=true forces LastTransitionTime to be refreshed even if reason is unchanged —
// use this on the "apply succeeded, waiting for slots" path so the watch suppression gate
// does not fire while placement is working.
func (r *CommittedResourceController) patchNotReady(ctx context.Context, cr *v1alpha1.CommittedResource, reason, message string, resetTimer bool) error {
	// Skip the write when nothing would change. Without this guard, every reconcile
	// in a steady Reserving/etc. state issues a patch because computeStatusSummary
	// receives time.Now() and may produce a different string, triggering the
	// CommittedResource self-watch and causing a continuous reconcile loop.
	// resetTimer=true forces a timestamp refresh — skip the guard in that case.
	if !resetTimer {
		cond := meta.FindStatusCondition(cr.Status.Conditions, v1alpha1.CommittedResourceConditionReady)
		if cond != nil &&
			cond.Status == metav1.ConditionFalse &&
			cond.Reason == reason &&
			cond.Message == message &&
			cond.ObservedGeneration == cr.Generation {
			return nil
		}
	}
	old := cr.DeepCopy()
	setReadyConditionFalse(&cr.Status.Conditions, reason, message, cr.Generation, resetTimer)
	cr.Status.StatusSummary = computeStatusSummary(cr.Spec, cr.Status, time.Now())
	if err := r.Status().Patch(ctx, cr, client.MergeFrom(old)); err != nil {
		return client.IgnoreNotFound(err)
	}
	return nil
}

// setReadyConditionFalse sets Ready=False with the given reason/message.
// Unlike meta.SetStatusCondition, it refreshes LastTransitionTime whenever Status OR Reason
// changes, so retryDelay and the watch suppression gate always measure time-in-current-reason.
// resetTimer forces a refresh even when reason is unchanged (use on the "apply succeeded,
// waiting for slots" path to clear the failure history).
func setReadyConditionFalse(conditions *[]metav1.Condition, reason, message string, generation int64, resetTimer bool) {
	now := metav1.Now()
	for i, c := range *conditions {
		if c.Type != v1alpha1.CommittedResourceConditionReady {
			continue
		}
		newCond := metav1.Condition{
			Type:               v1alpha1.CommittedResourceConditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: generation,
		}
		if !resetTimer && c.Status == metav1.ConditionFalse && c.Reason == reason {
			newCond.LastTransitionTime = c.LastTransitionTime
		} else {
			newCond.LastTransitionTime = now
		}
		(*conditions)[i] = newCond
		return
	}
	*conditions = append(*conditions, metav1.Condition{
		Type:               v1alpha1.CommittedResourceConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: generation,
		LastTransitionTime: now,
	})
}

// SetupWithManager sets up the controller with the Manager.
func (r *CommittedResourceController) SetupWithManager(mgr ctrl.Manager, mcl *multicluster.Client) error {
	ctx := context.Background()
	if err := indexReservationByCommitmentUUID(ctx, mcl); err != nil {
		return fmt.Errorf("failed to set up reservation field index: %w", err)
	}
	// Also register idxCommittedResourceByUUID here: the Reservation watch handler uses it to map
	// Reservation→CR. The UsageReconciler registers the same index, but it may not be set up when
	// commitmentsUsageDB is unconfigured. The once-guard in field_index.go makes this idempotent.
	if err := indexCommittedResourceByUUID(ctx, mcl); err != nil {
		return fmt.Errorf("failed to set up committed resource field index: %w", err)
	}
	if err := indexCommittedResourceByProjectID(ctx, mcl); err != nil {
		return fmt.Errorf("failed to set up committed resource project index: %w", err)
	}

	bldr := multicluster.BuildController(mcl, mgr)
	var err error
	bldr, err = bldr.WatchesMulticluster(
		&v1alpha1.CommittedResource{},
		&handler.EnqueueRequestForObject{},
	)
	if err != nil {
		return err
	}
	// Re-enqueue the parent CommittedResource when a child Reservation changes (e.g. external deletion).
	// Suppressed when the CR has been continuously in Reserving state for longer than
	// maxReservingAgeForSlowdown: a broken rollback creates reservation churn that would bypass
	// RequeueAfter and keep the controller in a tight loop. The Reservation watch is the fast path
	// for normal "waiting for placement" transitions; the RequeueAfter backoff handles retry.
	bldr, err = bldr.WatchesMulticluster(
		&v1alpha1.Reservation{},
		handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []ctrl.Request {
			res, ok := obj.(*v1alpha1.Reservation)
			if !ok || res.Spec.CommittedResourceReservation == nil {
				return nil
			}
			uuid := res.Spec.CommittedResourceReservation.CommitmentUUID
			var crList v1alpha1.CommittedResourceList
			if err := r.List(ctx, &crList, client.MatchingFields{idxCommittedResourceByUUID: uuid}); err != nil {
				LoggerFromContext(ctx).Error(err, "failed to list CommittedResources by UUID", "uuid", uuid)
				return nil
			}
			if len(crList.Items) == 0 {
				return nil
			}
			cr := &crList.Items[0]
			// Suppress fast-path re-enqueues only when the reservation belongs to the current
			// generation AND the CR has been in Reserving state for too long. A new spec (higher
			// generation) gets a fresh start.
			readyCond := meta.FindStatusCondition(cr.Status.Conditions, v1alpha1.CommittedResourceConditionReady)
			if readyCond != nil &&
				readyCond.Reason == v1alpha1.CommittedResourceReasonReserving &&
				readyCond.ObservedGeneration == cr.Generation &&
				time.Since(readyCond.LastTransitionTime.Time) > maxReservingAgeForSlowdown {
				LoggerFromContext(ctx).V(1).Info("Reserving state age exceeded threshold, watch re-enqueues suppressed — retrying via backoff timer only",
					"name", cr.Name, "reservingAge", time.Since(readyCond.LastTransitionTime.Time).Round(time.Second), "threshold", maxReservingAgeForSlowdown)
				return nil
			}
			return []ctrl.Request{{NamespacedName: types.NamespacedName{Name: cr.Name}}}
		}),
	)
	if err != nil {
		return err
	}
	// MaxConcurrentReconciles=1: the change-commitments API handler snapshots each CR's spec
	// before writing and restores it on rollback. Concurrent reconciles across overlapping
	// batch requests could interleave those snapshots and produce incorrect rollback state.
	return bldr.Named("committed-resource").
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 1,
		}).
		Complete(r)
}
