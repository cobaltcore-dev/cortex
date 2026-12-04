// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"
	"fmt"
	"time"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/cobaltcore-dev/cortex/internal/knowledge/extractor/plugins/compute"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/reservations"
	hv1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// ApplyResult contains the result of applying a commitment state.
type ApplyResult struct {
	// Created is the number of reservations created
	Created int
	// Deleted is the number of reservations deleted
	Deleted int
	// Repaired is the number of reservations repaired (metadata sync or recreated due to wrong config)
	Repaired int
	// TotalSlots is the total number of reservation slots that should exist after the apply.
	// Used by the CR controller to wait for the correct number of children in the cache.
	TotalSlots int
	// TouchedReservations are reservations that were created or updated
	TouchedReservations []v1alpha1.Reservation
	// RemovedReservations are reservations that were deleted
	RemovedReservations []v1alpha1.Reservation
}

// SlotLimitExceededError is returned by ApplyCommitmentState when the number of new reservation
// slots would exceed MaxSlots. It is a distinct type so callers can detect and metric it separately
// from ordinary capacity failures.
type SlotLimitExceededError struct {
	NewSlots int
	Limit    int
}

func (e *SlotLimitExceededError) Error() string {
	return fmt.Sprintf("commitment would create %d new reservation slots, exceeds limit of %d", e.NewSlots, e.Limit)
}

// ReservationManagerConfig holds options for ReservationManager.
type ReservationManagerConfig struct {
	// SlotCreationDelay adds a pause between consecutive Reservation CRD creates to spread
	// scheduler load across time rather than bursting all creates at once.
	SlotCreationDelay time.Duration
	// MaxSlots caps the number of new blind-scheduler slots created per apply call.
	// PAYG remapping slots and already-existing slots are excluded from this limit.
	// Only set by the caller on the AllowRejection=true (API) path.
	MaxSlots                int
	EnablePaygPreAllocation bool
	VMSource                reservations.VMSource
	// NoHostsFoundTTL is the minimum age of a NoHostsFound condition before the slot is
	// deleted and its memory reclaimed into the delta. A zero value disables TTL expiry.
	NoHostsFoundTTL time.Duration
	// OwnerObject, when set, is used to attach an owner reference to each newly created
	// Reservation so the API server cascade-deletes slots when the owner is deleted.
	OwnerObject client.Object
}

// ReservationManager handles CRUD operations for Reservation CRDs.
type ReservationManager struct {
	client.Client
	cfg ReservationManagerConfig
}

// NewReservationManager creates a ReservationManager using the given client and config.
func NewReservationManager(k8sClient client.Client, cfg ReservationManagerConfig) *ReservationManager {
	return &ReservationManager{
		Client: k8sClient,
		cfg:    cfg,
	}
}

// ApplyCommitmentState synchronizes Reservation CRDs to match the desired commitment state.
// This function performs CRUD operations (create/update/delete) on reservation slots to align
// with the capacity specified in desiredState.
//
// Entry points:
//   - from Syncer - periodic sync with Limes state
//   - from API ChangeCommitmentsHandler - batch processing of commitment changes
//
// The function is idempotent and handles:
//   - Repairing inconsistent slots (wrong flavor group/project)
//   - Creating new reservation slots when capacity increases
//   - Deleting unused/excess slots when capacity decreases
//   - Syncing reservation metadata for all remaining slots
//
// Returns ApplyResult containing touched/removed reservations and counts for metrics.
func (m *ReservationManager) ApplyCommitmentState(
	ctx context.Context,
	log logr.Logger,
	desiredState *CommitmentState,
	flavorGroups map[string]compute.FlavorGroupFeature,
	creator string,
) (*ApplyResult, error) {

	result := &ApplyResult{}

	log = log.WithName("reservation-manager")

	var allReservations v1alpha1.ReservationList
	if err := m.List(ctx, &allReservations, client.MatchingLabels{
		v1alpha1.LabelReservationType: v1alpha1.ReservationTypeLabelCommittedResource,
	}); err != nil {
		return nil, fmt.Errorf("failed to list reservations: %w", err)
	}

	var existing []v1alpha1.Reservation
	for _, res := range allReservations.Items {
		if res.Spec.CommittedResourceReservation != nil &&
			res.Spec.CommittedResourceReservation.CommitmentUUID == desiredState.CommitmentUUID {
			existing = append(existing, res)
		}
	}

	flavorGroup, exists := flavorGroups[desiredState.FlavorGroupName]

	if !exists {
		return nil, fmt.Errorf("flavor group not found: %s", desiredState.FlavorGroupName)
	}
	if len(flavorGroup.Flavors) == 0 {
		return nil, fmt.Errorf("flavor group %s has no flavors", desiredState.FlavorGroupName)
	}
	deltaMemoryBytes := desiredState.TotalMemoryBytes
	for _, res := range existing {
		memoryQuantity := res.Spec.Resources[hv1.ResourceMemory]
		deltaMemoryBytes -= memoryQuantity.Value()
	}

	hasChanges := deltaMemoryBytes != 0

	nextSlotIndex := GetNextSlotIndex(existing)

	// Phase 3 (DELETE): Delete inconsistent reservations (wrong flavor group, project, or AZ).
	// AZ is included because the reservation is pinned to a specific host; changing AZ requires
	// re-placement on a host in the new AZ — patching the spec field in place is not sufficient.
	// They will be recreated with correct metadata in subsequent phases.
	var validReservations []v1alpha1.Reservation
	for _, res := range existing {
		if !res.Spec.CommittedResourceReservation.MatchesGroup(desiredState.ProjectID, desiredState.FlavorGroupName) ||
			res.Spec.AvailabilityZone != desiredState.AvailabilityZone {
			log.Info("Found a reservation with wrong flavor group, project, or AZ, delete and recreate afterward",
				"commitmentUUID", desiredState.CommitmentUUID,
				"name", res.Name,
				"expectedFlavorGroup", desiredState.FlavorGroupName,
				"actualFlavorGroup", res.Spec.CommittedResourceReservation.ResourceGroup,
				"expectedProjectID", desiredState.ProjectID,
				"actualProjectID", res.Spec.CommittedResourceReservation.ProjectID,
				"expectedAZ", desiredState.AvailabilityZone,
				"actualAZ", res.Spec.AvailabilityZone)
			result.Repaired++
			result.RemovedReservations = append(result.RemovedReservations, res)
			memValue := res.Spec.Resources[hv1.ResourceMemory]
			deltaMemoryBytes += memValue.Value()

			if err := client.IgnoreNotFound(m.Delete(ctx, &res)); err != nil {
				return result, fmt.Errorf("failed to delete reservation %s: %w", res.Name, err)
			}
		} else {
			validReservations = append(validReservations, res)
		}
	}
	existing = validReservations

	// Phase 3.5 (DELETE): Delete reservation slots stuck in NoHostsFound beyond TTL.
	// Reclaims their memory into deltaMemoryBytes so Phase 4.5/5 can retry placement.
	if m.cfg.NoHostsFoundTTL > 0 {
		var activeReservations []v1alpha1.Reservation
		for _, res := range existing {
			cond := meta.FindStatusCondition(res.Status.Conditions, v1alpha1.ReservationConditionReady)
			if res.Spec.TargetHost == "" &&
				cond != nil &&
				cond.Reason == "NoHostsFound" &&
				time.Since(cond.LastTransitionTime.Time) > m.cfg.NoHostsFoundTTL {
				log.Info("deleting reservation slot stuck in NoHostsFound beyond TTL",
					"commitmentUUID", desiredState.CommitmentUUID,
					"name", res.Name,
					"noHostsFoundSince", cond.LastTransitionTime.Time,
					"ttl", m.cfg.NoHostsFoundTTL,
				)
				if err := client.IgnoreNotFound(m.Delete(ctx, &res)); err != nil {
					return result, fmt.Errorf("failed to delete reservation %s: %w", res.Name, err)
				}
				result.Deleted++
				result.RemovedReservations = append(result.RemovedReservations, res)
				memValue := res.Spec.Resources[hv1.ResourceMemory]
				deltaMemoryBytes += memValue.Value()
			} else {
				activeReservations = append(activeReservations, res)
			}
		}
		existing = activeReservations
	}

	// Phase 4 (DELETE): Remove reservations (capacity decreased)
	for deltaMemoryBytes < 0 && len(existing) > 0 {
		// prefer ones that are not scheduled, or alternatively, unused reservation slot, or simply remove last one
		var reservationToDelete *v1alpha1.Reservation
		for i, res := range existing {
			if res.Spec.TargetHost == "" {
				reservationToDelete = &res
				existing = append(existing[:i], existing[i+1:]...) // remove from existing list
				break
			}
		}
		if reservationToDelete == nil {
			for i, res := range existing {
				if res.Status.CommittedResourceReservation == nil || len(res.Status.CommittedResourceReservation.Allocation) == 0 {
					reservationToDelete = &res
					existing = append(existing[:i], existing[i+1:]...) // remove from existing list
					break
				}
			}
		}
		if reservationToDelete == nil {
			reservationToDelete = &existing[len(existing)-1]
			existing = existing[:len(existing)-1] // remove from existing list
		}
		result.RemovedReservations = append(result.RemovedReservations, *reservationToDelete)
		result.Deleted++
		memValue := reservationToDelete.Spec.Resources[hv1.ResourceMemory]
		deltaMemoryBytes += memValue.Value()

		if err := client.IgnoreNotFound(m.Delete(ctx, reservationToDelete)); err != nil {
			return result, fmt.Errorf("failed to delete reservation %s: %w", reservationToDelete.Name, err)
		}
	}

	// Phase 4.5 (PAYG PRE-ALLOCATE): absorb existing PAYG VMs into pre-populated slots.
	// Creates one slot per PAYG VM (largest-first), consuming the delta.
	// Any remaining delta falls through to Phase 5 (blind scheduler).
	if m.cfg.EnablePaygPreAllocation && m.cfg.VMSource != nil && deltaMemoryBytes > 0 && desiredState.AvailabilityZone != "" {
		scanStart := time.Now()
		candidatesByHV, scanErr := ScanAZForPaygCandidates(
			ctx, m.Client, m.cfg.VMSource,
			desiredState.AvailabilityZone, desiredState.ProjectID, flavorGroup,
		)
		if scanErr != nil {
			log.Error(scanErr, "PAYG candidate scan failed, falling back to blind scheduling")
		} else {
			var allCandidates []PAYGCandidate
			for _, hvCandidates := range candidatesByHV {
				allCandidates = append(allCandidates, hvCandidates...)
			}
			sortCandidatesDesc(allCandidates)

			for deltaMemoryBytes > 0 && len(allCandidates) > 0 {
				// Largest remaining candidate that fits the delta (candidates sorted descending by RemainingMemoryMB).
				// If none fit, pick the smallest to minimize waste on the undersized slot.
				idx := len(allCandidates) - 1
				for i, c := range allCandidates {
					if int64(c.RemainingMemoryMB())*1024*1024 <= deltaMemoryBytes { //nolint:gosec // bounded by flavor specs
						idx = i
						break
					}
				}
				candidate := allCandidates[idx]
				allCandidates = append(allCandidates[:idx], allCandidates[idx+1:]...)

				candidateMemBytes := int64(candidate.RemainingMemoryMB()) * 1024 * 1024 //nolint:gosec // bounded by flavor specs
				slotMemoryBytes := candidateMemBytes
				if slotMemoryBytes > deltaMemoryBytes {
					slotMemoryBytes = deltaMemoryBytes
				}
				slotMemoryMB := uint64(slotMemoryBytes) / (1024 * 1024)
				reservation, err := newPaygReservation(desiredState, nextSlotIndex, candidate, slotMemoryMB, candidate.RemainingCPUCores(), flavorGroup, creator, m.cfg.OwnerObject, m.Scheme())
				if err != nil {
					return result, fmt.Errorf("failed to set owner reference on PAYG reservation slot %d: %w", nextSlotIndex, err)
				}
				deltaMemoryBytes -= slotMemoryBytes
				result.Created++
				result.TouchedReservations = append(result.TouchedReservations, *reservation)

				if err := m.Create(ctx, reservation); err != nil {
					if apierrors.IsAlreadyExists(err) {
						return result, fmt.Errorf("reservation %s already exists (collision detected): %w", reservation.Name, err)
					}
					return result, fmt.Errorf("failed to create PAYG reservation slot %d: %w", nextSlotIndex, err)
				}
				log.V(1).Info("created PAYG pre-allocated reservation slot",
					"slot", reservation.Name,
					"host", candidate.HVName,
					"vm", candidate.VMID,
					"flavorName", candidate.FlavorName,
					"slotMemoryMB", slotMemoryMB,
				)
				nextSlotIndex++

				if m.cfg.SlotCreationDelay > 0 && deltaMemoryBytes > 0 {
					timer := time.NewTimer(m.cfg.SlotCreationDelay)
					select {
					case <-ctx.Done():
						timer.Stop()
						return result, ctx.Err()
					case <-timer.C:
					}
				}
			}
		}
		log.V(1).Info("PAYG remapping done", "slotsCreated", result.Created, "durationMs", time.Since(scanStart).Milliseconds())
	} else {
		log.V(1).Info("PAYG pre-allocation skipped",
			"enabled", m.cfg.EnablePaygPreAllocation,
			"vmSourceConfigured", m.cfg.VMSource != nil,
			"deltaMemoryBytes", deltaMemoryBytes,
			"availabilityZone", desiredState.AvailabilityZone,
		)
	}

	newSlots := countNewSlots(deltaMemoryBytes, flavorGroup)
	if newSlots > 0 {
		// MaxSlots caps only blind-scheduler slots (PAYG remapping slots and existing slots are excluded).
		if m.cfg.MaxSlots > 0 && newSlots > m.cfg.MaxSlots {
			return nil, &SlotLimitExceededError{NewSlots: newSlots, Limit: m.cfg.MaxSlots}
		}
		log.V(1).Info("creating reservation slots",
			"commitmentUUID", desiredState.CommitmentUUID,
			"slots", newSlots,
			"slotCreationDelay", m.cfg.SlotCreationDelay,
		)
	}
	smallestMemBytes := int64(flavorGroup.SmallestFlavor.MemoryMB) * 1024 * 1024 //nolint:gosec
	if smallestMemBytes == 0 {
		smallestMemBytes = 1 // SmallestFlavor not populated; fall back to >0 behavior
	}
	for deltaMemoryBytes >= smallestMemBytes {
		// Select the largest flavor that fits the remaining delta (flavors sorted descending by memory).
		flavorInGroup, memoryBytes := selectFlavor(deltaMemoryBytes, flavorGroup)
		reservation, err := m.newReservation(desiredState, nextSlotIndex, flavorInGroup, memoryBytes, creator)
		if err != nil {
			return result, fmt.Errorf("failed to set owner reference on reservation slot %d: %w", nextSlotIndex, err)
		}
		result.TouchedReservations = append(result.TouchedReservations, *reservation)
		deltaMemoryBytes -= memoryBytes
		result.Created++

		if err := m.Create(ctx, reservation); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return result, fmt.Errorf(
					"reservation %s already exists (collision detected): %w",
					reservation.Name, err)
			}
			return result, fmt.Errorf(
				"failed to create reservation slot %d: %w",
				nextSlotIndex, err)
		}

		nextSlotIndex++

		// Throttle: pause between consecutive creates to spread scheduler load.
		// Skip after the last slot (delta < smallestMemBytes) — no follow-up create to defer.
		if m.cfg.SlotCreationDelay > 0 && deltaMemoryBytes >= smallestMemBytes {
			timer := time.NewTimer(m.cfg.SlotCreationDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return result, ctx.Err()
			case <-timer.C:
			}
		}
	}

	// Phase 6 (UPDATE): Sync metadata for remaining reservations
	for i := range existing {
		updated, err := m.syncReservationMetadata(ctx, log, &existing[i], desiredState)
		if err != nil {
			return result, err
		}
		if updated != nil {
			result.TouchedReservations = append(result.TouchedReservations, *updated)
			result.Repaired++
		}
	}

	if hasChanges || result.Created > 0 || len(result.RemovedReservations) > 0 || result.Repaired > 0 {
		log.Info("commitment state sync completed",
			"commitmentUUID", desiredState.CommitmentUUID,
			"created", result.Created,
			"deleted", result.Deleted,
			"repaired", result.Repaired,
			"total", len(existing)+result.Created)
	}

	result.TotalSlots = len(existing) + result.Created
	return result, nil
}

// syncReservationMetadata updates reservation metadata if it differs from desired state.
func (m *ReservationManager) syncReservationMetadata(
	ctx context.Context,
	logger logr.Logger,
	reservation *v1alpha1.Reservation,
	state *CommitmentState,
) (*v1alpha1.Reservation, error) {

	if (state.CommitmentUUID != "" && reservation.Spec.CommittedResourceReservation.CommitmentUUID != state.CommitmentUUID) ||
		(state.DomainID != "" && reservation.Spec.CommittedResourceReservation.DomainID != state.DomainID) ||
		(state.StartTime != nil && (reservation.Spec.StartTime == nil || !reservation.Spec.StartTime.Time.Equal(*state.StartTime))) ||
		(state.EndTime != nil && (reservation.Spec.EndTime == nil || !reservation.Spec.EndTime.Time.Equal(*state.EndTime))) {
		// Apply patch
		logger.V(1).Info("syncing reservation metadata",
			"reservation", reservation.Name,
			"commitmentUUID", state.CommitmentUUID,
		)

		patch := client.MergeFrom(reservation.DeepCopy())

		if state.CommitmentUUID != "" {
			reservation.Spec.CommittedResourceReservation.CommitmentUUID = state.CommitmentUUID
		}
		if state.DomainID != "" {
			reservation.Spec.CommittedResourceReservation.DomainID = state.DomainID
		}
		if state.StartTime != nil {
			reservation.Spec.StartTime = &metav1.Time{Time: *state.StartTime}
		}
		if state.EndTime != nil {
			reservation.Spec.EndTime = &metav1.Time{Time: *state.EndTime}
		}

		if err := m.Patch(ctx, reservation, patch); err != nil {
			return nil, fmt.Errorf("failed to patch reservation %s: %w",
				reservation.Name, err)
		}

		return reservation, nil
	}
	return nil, nil // No changes needed
}

// selectFlavor picks the largest flavor whose memory fits within deltaMemoryBytes.
// Returns the selected flavor and its memory in bytes. If no flavor fits, returns the
// smallest flavor with memoryBytes = deltaMemoryBytes (consumes the full remainder).
func selectFlavor(deltaMemoryBytes int64, flavorGroup compute.FlavorGroupFeature) (flavor compute.FlavorInGroup, memoryBytes int64) {
	flavor = flavorGroup.Flavors[len(flavorGroup.Flavors)-1]
	memoryBytes = deltaMemoryBytes
	for _, f := range flavorGroup.Flavors {
		fMemBytes := int64(f.MemoryMB) * 1024 * 1024 //nolint:gosec // flavor memory from specs, realistically bounded
		if fMemBytes <= deltaMemoryBytes {
			flavor = f
			memoryBytes = fMemBytes
			break
		}
	}
	return
}

// countNewSlots returns how many Reservation slots would be created to cover deltaMemoryBytes.
// Used to pre-check MaxSlots before creating any slots, so a limit violation never leaves partial state.
func countNewSlots(deltaMemoryBytes int64, flavorGroup compute.FlavorGroupFeature) int {
	smallestMemBytes := int64(flavorGroup.SmallestFlavor.MemoryMB) * 1024 * 1024 //nolint:gosec
	if smallestMemBytes == 0 {
		smallestMemBytes = 1
	}
	count := 0
	for deltaMemoryBytes >= smallestMemBytes {
		_, memoryBytes := selectFlavor(deltaMemoryBytes, flavorGroup)
		deltaMemoryBytes -= memoryBytes
		count++
	}
	return count
}

func (m *ReservationManager) newReservation(
	state *CommitmentState,
	slotIndex int,
	flavorInGroup compute.FlavorInGroup,
	memoryBytes int64,
	creator string,
) (*v1alpha1.Reservation, error) {

	namePrefix := state.NamePrefix
	if namePrefix == "" {
		namePrefix = fmt.Sprintf("commitment-%s-", state.CommitmentUUID)
	}
	name := fmt.Sprintf("%s%d", namePrefix, slotIndex)

	// Scale CPU proportionally when the slot covers less than the full flavor memory.
	// This happens when deltaMemoryBytes is smaller than the smallest available flavor.
	flavorMemBytes := int64(flavorInGroup.MemoryMB) * 1024 * 1024 //nolint:gosec
	cpus := int64(flavorInGroup.VCPUs)                            //nolint:gosec // VCPUs from flavor specs, realistically bounded
	if flavorMemBytes > 0 && memoryBytes < flavorMemBytes {
		cpus = int64(flavorInGroup.VCPUs) * memoryBytes / flavorMemBytes //nolint:gosec
	}

	spec := v1alpha1.ReservationSpec{
		Type:             v1alpha1.ReservationTypeCommittedResource,
		SchedulingDomain: v1alpha1.SchedulingDomainNova,
		Resources: map[hv1.ResourceName]resource.Quantity{
			hv1.ResourceMemory: *resource.NewQuantity(
				memoryBytes,
				resource.BinarySI,
			),
			hv1.ResourceCPU: *resource.NewQuantity(
				cpus,
				resource.DecimalSI,
			),
		},
		CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{
			ProjectID:       state.ProjectID,
			CommitmentUUID:  state.CommitmentUUID,
			DomainID:        state.DomainID,
			ResourceGroup:   state.FlavorGroupName,
			ResourceName:    flavorInGroup.Name,
			Creator:         creator,
			PrimaryResource: primaryResourceForCommitment(state.ResourceType),
		},
	}

	if state.AvailabilityZone != "" {
		spec.AvailabilityZone = state.AvailabilityZone
	}

	if state.StartTime != nil {
		spec.StartTime = &metav1.Time{Time: *state.StartTime}
	}
	if state.EndTime != nil {
		spec.EndTime = &metav1.Time{Time: *state.EndTime}
	}

	reservation := &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				v1alpha1.LabelReservationType: v1alpha1.ReservationTypeLabelCommittedResource,
			},
			Annotations: map[string]string{
				v1alpha1.AnnotationCreatorRequestID: state.CreatorRequestID,
			},
		},
		Spec: spec,
	}
	if m.cfg.OwnerObject != nil {
		if err := controllerutil.SetControllerReference(m.cfg.OwnerObject, reservation, m.Scheme()); err != nil {
			return nil, err
		}
	}
	return reservation, nil
}

// newPaygReservation creates a Reservation pre-populated with a PAYG VM.
// The slot uses the candidate's exact flavor name and the given slotMemoryMB (which may be
// less than candidate.MemoryMB when the remaining CR delta is smaller than the VM's memory).
// CPU is sized proportionally to the memory fraction, capped at availableCPU (the VM's
// remaining CPU cores after prior allocations).
func newPaygReservation(
	state *CommitmentState,
	slotIndex int,
	candidate PAYGCandidate,
	slotMemoryMB uint64,
	availableCPU int64,
	flavorGroup compute.FlavorGroupFeature,
	creator string,
	ownerObject client.Object,
	scheme *runtime.Scheme,
) (*v1alpha1.Reservation, error) {

	namePrefix := state.NamePrefix
	if namePrefix == "" {
		namePrefix = fmt.Sprintf("commitment-%s-", state.CommitmentUUID)
	}
	name := fmt.Sprintf("%s%d", namePrefix, slotIndex)

	// Find the minimum VCPUs among all flavors in the group with the same memory as this candidate.
	// Using the floor CPU count for the memory tier ensures the slot spec stays valid when a
	// replacement VM arrives with a lower CPU:memory ratio than the original.
	minCPUsForMemory := candidate.CPUCores
	for _, f := range flavorGroup.Flavors {
		if int64(f.MemoryMB) == int64(candidate.MemoryMB) && int64(f.VCPUs) < minCPUsForMemory { //nolint:gosec
			minCPUsForMemory = int64(f.VCPUs) //nolint:gosec
		}
	}
	// Scale CPU proportionally to the memory fraction, then cap at what the VM actually has left.
	var cpus int64
	if candidate.MemoryMB > 0 {
		cpus = minCPUsForMemory * int64(slotMemoryMB) / int64(candidate.MemoryMB) //nolint:gosec
	}
	if availableCPU < cpus {
		cpus = availableCPU
	}

	memoryBytes := int64(slotMemoryMB) * 1024 * 1024 //nolint:gosec // bounded by CR amount
	spec := v1alpha1.ReservationSpec{
		Type:             v1alpha1.ReservationTypeCommittedResource,
		SchedulingDomain: v1alpha1.SchedulingDomainNova,
		TargetHost:       candidate.HVName,
		Resources: map[hv1.ResourceName]resource.Quantity{
			hv1.ResourceMemory: *resource.NewQuantity(memoryBytes, resource.BinarySI),
			hv1.ResourceCPU:    *resource.NewQuantity(cpus, resource.DecimalSI),
		},
		CommittedResourceReservation: &v1alpha1.CommittedResourceReservationSpec{
			ProjectID:       state.ProjectID,
			CommitmentUUID:  state.CommitmentUUID,
			DomainID:        state.DomainID,
			ResourceGroup:   state.FlavorGroupName,
			ResourceName:    candidate.FlavorName,
			Creator:         creator,
			PrimaryResource: primaryResourceForCommitment(state.ResourceType),
		},
	}
	if state.AvailabilityZone != "" {
		spec.AvailabilityZone = state.AvailabilityZone
	}
	if state.StartTime != nil {
		spec.StartTime = &metav1.Time{Time: *state.StartTime}
	}
	if state.EndTime != nil {
		spec.EndTime = &metav1.Time{Time: *state.EndTime}
	}

	reservation := &v1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				v1alpha1.LabelReservationType: v1alpha1.ReservationTypeLabelCommittedResource,
			},
			Annotations: map[string]string{
				v1alpha1.AnnotationCreatorRequestID:    state.CreatorRequestID,
				v1alpha1.AnnotationCandidateAllocation: candidate.VMID,
			},
		},
		Spec: spec,
	}
	if ownerObject != nil {
		if err := controllerutil.SetControllerReference(ownerObject, reservation, scheme); err != nil {
			return nil, err
		}
	}
	return reservation, nil
}

func primaryResourceForCommitment(rt v1alpha1.CommittedResourceType) hv1.ResourceName { //nolint:unparam
	switch rt {
	case v1alpha1.CommittedResourceTypeMemory:
		return hv1.ResourceMemory
	default:
		return hv1.ResourceMemory
	}
}
