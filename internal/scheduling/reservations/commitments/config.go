// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"sort"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// CapacityModeReservationSlots is the default capacity mode: RAM commitments are backed by
	// Reservation CRD slot creation. This is equivalent to the absent/zero-value field.
	CapacityModeReservationSlots = "reservationSlots"
	// CapacityModeGlobalArithmetic skips slot creation; instead the controller checks headroom
	// arithmetically against FlavorGroupCapacity CRD totals (same logic as cores).
	CapacityModeGlobalArithmetic = "globalArithmetic"
)

// Config aggregates configuration for all commitments components.
// Each controller and the API have their own sub-struct so that unrelated
// fields are never visible to the wrong component.
type Config struct {
	ReservationController       ReservationControllerConfig       `json:"committedResourceReservationController"`
	CommittedResourceController CommittedResourceControllerConfig `json:"committedResourceController"`
	UsageReconciler             UsageReconcilerConfig             `json:"committedResourceUsageReconciler"`
	RepairReconciler            RepairReconcilerConfig            `json:"committedResourceRepairReconciler"`
	API                         APIConfig                         `json:"committedResourceAPI"`

	// DatasourceName is the name of the Datasource CRD that provides database
	// connection info. Used to construct the UsageDBClient for report-usage and usage reconciler.
	DatasourceName string `json:"datasourceName,omitempty"`
}

// UsageReconcilerConfig holds tuning knobs for the usage reconciler.
type UsageReconcilerConfig struct {
	// CooldownInterval is the minimum time between usage reconcile runs for the same CommittedResource.
	// If a reconcile ran within this window, the next trigger is deferred until the window expires.
	// This interval also acts as the periodic fallback: every successful reconcile schedules the
	// next run after this duration so that changes not caught by watches are still picked up.
	CooldownInterval metav1.Duration `json:"cooldownInterval"`
}

func DefaultUsageReconcilerConfig() UsageReconcilerConfig {
	return UsageReconcilerConfig{
		CooldownInterval: metav1.Duration{Duration: 5 * time.Minute},
	}
}

// ApplyDefaults fills in zero-value fields from the defaults, leaving explicitly configured values intact.
func (c *UsageReconcilerConfig) ApplyDefaults() {
	d := DefaultUsageReconcilerConfig()
	if c.CooldownInterval.Duration == 0 {
		c.CooldownInterval = d.CooldownInterval
	}
}

// RepairReconcilerConfig holds tuning knobs for the repair reconciler.
type RepairReconcilerConfig struct {
	// Enabled controls whether the repair reconciler is started.
	// Defaults to false; set to true to activate automatic repair of reservation slot drift.
	Enabled bool `json:"enabled,omitempty"`
	// MinInterval is the minimum time between repair runs for the same CommittedResource.
	// If a repair ran within this window, the next trigger is deferred until the window expires.
	// Defaults to 1 hour.
	MinInterval metav1.Duration `json:"minInterval"`
	// MaxInterval is the maximum time between repair runs for the same CommittedResource.
	// Every successful repair schedules the next run after this duration so that slot drift
	// is eventually corrected even without watch events.
	// Defaults to 24 hours.
	MaxInterval metav1.Duration `json:"maxInterval"`
}

func DefaultRepairReconcilerConfig() RepairReconcilerConfig {
	return RepairReconcilerConfig{
		MinInterval: metav1.Duration{Duration: 1 * time.Hour},
		MaxInterval: metav1.Duration{Duration: 24 * time.Hour},
	}
}

// ApplyDefaults fills in zero-value fields from the defaults, leaving explicitly configured values intact.
func (c *RepairReconcilerConfig) ApplyDefaults() {
	d := DefaultRepairReconcilerConfig()
	if c.MinInterval.Duration == 0 {
		c.MinInterval = d.MinInterval
	}
	if c.MaxInterval.Duration == 0 {
		c.MaxInterval = d.MaxInterval
	}
}

// ReservationControllerConfig holds tuning knobs for the Reservation CRD controller.
type ReservationControllerConfig struct {
	// RequeueIntervalActive is how often to re-verify a healthy Reservation CRD.
	RequeueIntervalActive metav1.Duration `json:"requeueIntervalActive"`
	// RequeueIntervalRetry is the back-off interval when knowledge is unavailable.
	RequeueIntervalRetry metav1.Duration `json:"requeueIntervalRetry"`
	// OversubscriptionGracePeriod is how long to wait after detecting host over-subscription
	// before evicting slots. Gives other controllers (e.g. failover) time to self-heal.
	OversubscriptionGracePeriod metav1.Duration `json:"oversubscriptionGracePeriod,omitempty"`
	// OversubscriptionMinCheckInterval is the minimum time between consecutive over-subscription
	// checks for the same host. Independent of RequeueIntervalActive so it can be tuned
	// to a value shorter than the grace period without affecting normal reconcile cadence.
	// Defaults to 30s.
	OversubscriptionMinCheckInterval metav1.Duration `json:"oversubscriptionMinCheckInterval,omitempty"`
	// EnableOversubscriptionCheck enables the HostOversubscriptionController, which watches
	// Hypervisor objects and detects committed-resource oversubscription.
	// When false, the controller is not wired up and no oversubscription detection runs.
	EnableOversubscriptionCheck bool `json:"enableOversubscriptionCheck,omitempty"`
	// EnableOversubscriptionReservationEviction controls whether the oversubscription controller
	// actively evicts reservation slots when a host is over-subscribed.
	// When false, violations are detected and exposed via metrics but no eviction is performed.
	// Has no effect when EnableOversubscriptionCheck is false.
	EnableOversubscriptionReservationEviction bool `json:"enableOversubscriptionReservationEviction,omitempty"`
	// PipelineDefault is the fallback pipeline when no FlavorGroupPipelines entry matches.
	PipelineDefault string `json:"pipelineDefault"`
	// FlavorGroupPipelines maps flavor group IDs to pipeline names; "*" acts as catch-all.
	FlavorGroupPipelines map[string]string `json:"flavorGroupPipelines,omitempty"`
	// KeystoneSecretRef references a Kubernetes Secret that holds OpenStack credentials
	// used to resolve domain IDs to domain names for the domain_name scheduler hint.
	// The secret must contain the same keys as the syncer's keystoneSecretRef.
	// When empty, domain name resolution is skipped and filter_external_customer will
	// not enforce domain restrictions for CR reservations.
	KeystoneSecretRef corev1.SecretReference `json:"keystoneSecretRef,omitempty"`
	// SSOSecretRef is an optional reference to a Secret holding SSO credentials.
	// Required in environments that use SSO-based Keystone authentication.
	// When nil, http.DefaultClient is used, which will fail in SSO-only environments.
	SSOSecretRef *corev1.SecretReference `json:"ssoSecretRef,omitempty"`
}

// CommittedResourceControllerConfig holds tuning knobs for the CommittedResource CRD controller.
type CommittedResourceControllerConfig struct {
	// RequeueIntervalRetry is the base back-off interval when placement fails (AllowRejection=false path).
	// The actual delay doubles with each consecutive failure: base * 2^min(failures, 6), capped at MaxRequeueInterval.
	// If zero (unconfigured), backoff is disabled and the controller retries immediately on every failure.
	RequeueIntervalRetry metav1.Duration `json:"requeueIntervalRetry"`

	// MaxRequeueInterval caps the exponential backoff delay.
	// Once this ceiling is reached, every subsequent retry fires after exactly this interval.
	MaxRequeueInterval metav1.Duration `json:"maxRequeueInterval"`

	// SlotCreationDelay is the pause inserted between consecutive Reservation CRD creates.
	// Spreads scheduler calls over time instead of bursting them all at once.
	// 0 disables the delay.
	SlotCreationDelay metav1.Duration `json:"slotCreationDelay"`

	// MaxSlotsPerCommitment caps the number of Reservation CRDs that may be created for a single
	// CommittedResource on the AllowRejection=true (API) path. Requests that would exceed this
	// limit are rejected immediately before any slots are created.
	// Has no effect on the AllowRejection=false (syncer) path.
	// 0 disables the cap.
	MaxSlotsPerCommitment int `json:"maxSlotsPerCommitment"`

	// EnablePaygPreAllocation enables scanning the AZ for existing PAYG VMs before creating
	// blind reservation slots. When true, the controller absorbs matching PAYG VMs into
	// pre-populated slots, consuming CR delta before falling back to the blind scheduler path.
	EnablePaygPreAllocation bool `json:"enablePaygPreAllocation,omitempty"`

	// NoHostsFoundTTL is how long a slot can remain unplaced before it is deleted,
	// allowing PAYG VM remapping and re-sizing to be retried. A zero value disables TTL expiry.
	NoHostsFoundTTL metav1.Duration `json:"noHostsFoundTTL,omitempty"`

	// FlavorGroupResourceConfig maps flavor group IDs to resource flag configs; "*" acts as catch-all.
	// Not read from JSON — populated by the caller in main.go from the shared APIConfig.
	FlavorGroupResourceConfig map[string]FlavorGroupResourcesConfig
}

// ResourceTypeConfig holds per-resource flags for a single resource type within a flavor group.
type ResourceTypeConfig struct {
	HandlesCommitments bool `json:"handlesCommitments"`
	HandlesDryRun      bool `json:"handlesDryRun"`
	HasCapacity        bool `json:"hasCapacity"`
	HasQuota           bool `json:"hasQuota"`
}

// RAMResourceTypeConfig extends ResourceTypeConfig with RAM-specific unit configuration.
type RAMResourceTypeConfig struct {
	HandlesCommitments bool `json:"handlesCommitments"`
	HandlesDryRun      bool `json:"handlesDryRun"`
	HasCapacity        bool `json:"hasCapacity"`
	HasQuota           bool `json:"hasQuota"`
	// RAMUnitGiB is the size of one declared LIQUID RAM unit in GiB.
	// Fixed-ratio groups set this to the smallest flavor's RAM (e.g. 480 for a 480 GiB HANA slot).
	// Variable-ratio groups set this to 1 (1 unit = 1 GiB).
	// Defaults to 1 if unset.
	RAMUnitGiB uint64 `json:"ramUnitGiB,omitempty"`
	// CapacityMode controls how RAM commitments are accepted.
	// "reservationSlots" (default, also applies when empty): Reservation CRDs are created as normal.
	// "globalArithmetic": skips slot creation; headroom is checked arithmetically against
	// FlavorGroupCapacity CRD totals, the same way cores commitments are handled.
	CapacityMode string `json:"capacityMode"`
}

// RAMUnitMiB returns the RAM unit in MiB (RAMUnitGiB × 1024), defaulting to 1024 if unset.
func (c RAMResourceTypeConfig) RAMUnitMiB() uint64 {
	if c.RAMUnitGiB > 0 {
		return c.RAMUnitGiB * 1024
	}
	return 1024
}

// DeclaredUnitsToGiB converts a value in declared LIQUID units to GiB.
func (c RAMResourceTypeConfig) DeclaredUnitsToGiB(units int64) int64 {
	return units * int64(c.RAMUnitMiB()) / 1024 //nolint:gosec
}

// GiBToDeclaredUnits converts a GiB value to declared LIQUID units.
func (c RAMResourceTypeConfig) GiBToDeclaredUnits(gib int64) int64 {
	return gib * 1024 / int64(c.RAMUnitMiB()) //nolint:gosec
}

// FlavorGroupResourcesConfig groups resource type configs for the three resources of a flavor group.
type FlavorGroupResourcesConfig struct {
	RAM       RAMResourceTypeConfig `json:"ram"`
	Cores     ResourceTypeConfig    `json:"cores"`
	Instances ResourceTypeConfig    `json:"instances"`
}

// LogFlavorGroupResourceConfig logs the effective RAM unit for each configured flavor group.
// It warns when RAMUnitGiB is 0, which silently defaults to 1 GiB.
func LogFlavorGroupResourceConfig(log logr.Logger, cfg map[string]FlavorGroupResourcesConfig) {
	if len(cfg) == 0 {
		log.Info("flavorGroupResourceConfig not set; all flavor groups will use default RAM unit of 1 GiB")
		return
	}
	groups := make([]string, 0, len(cfg))
	for g := range cfg {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	for _, groupName := range groups {
		resCfg := cfg[groupName]
		if resCfg.RAM.RAMUnitGiB == 0 {
			log.Info("WARNING: ramUnitGiB not configured for flavor group, defaulting to 1 GiB",
				"flavorGroup", groupName)
		} else {
			log.V(1).Info("flavor group RAM unit",
				"flavorGroup", groupName, "ramUnitGiB", resCfg.RAM.RAMUnitGiB)
		}
	}
}

// ResourceConfigForGroup returns the resource config for the given flavor group name,
// falling back to the "*" catch-all if no exact match exists.
func ResourceConfigForGroup(cfg map[string]FlavorGroupResourcesConfig, groupName string) FlavorGroupResourcesConfig {
	if cfg != nil {
		if c, ok := cfg[groupName]; ok {
			return c
		}
		if c, ok := cfg["*"]; ok {
			return c
		}
	}
	return FlavorGroupResourcesConfig{}
}

// APIConfig holds configuration for the LIQUID commitment HTTP endpoints.
type APIConfig struct {
	// EnableChangeCommitments controls whether the change-commitments endpoint is active.
	// When false the endpoint returns HTTP 503; the info endpoint remains available.
	EnableChangeCommitments bool `json:"enableChangeCommitments"`
	// EnableReportUsage controls whether the report-usage endpoint is active.
	EnableReportUsage bool `json:"enableReportUsage"`
	// EnableReportCapacity controls whether the report-capacity endpoint is active.
	EnableReportCapacity bool `json:"enableReportCapacity"`
	// EnableQuotaAPI controls whether the quota API endpoint is active.
	// When false, the endpoint will return HTTP 503 Service Unavailable.
	EnableQuotaAPI bool `json:"enableQuota"`
	// WatchTimeout is how long the change-commitments handler polls CommittedResource
	// CRD conditions before giving up and rolling back.
	WatchTimeout metav1.Duration `json:"watchTimeout"`
	// WatchPollInterval is how frequently the change-commitments handler polls
	// CommittedResource CRD conditions while waiting for the controller outcome.
	WatchPollInterval metav1.Duration `json:"watchPollInterval"`
	// FlavorGroupResourceConfig maps flavor group IDs to resource flag configs; "*" acts as catch-all.
	FlavorGroupResourceConfig map[string]FlavorGroupResourcesConfig `json:"flavorGroupResourceConfig,omitempty"`
	// QuotaServedAvailabilityZones restricts quota handling to these AZs.
	// Quota received for AZs not in this list is silently skipped.
	// If empty/nil, no pre-filtering is applied (relies on error-based fallback).
	QuotaServedAvailabilityZones []string `json:"quotaServedAvailabilityZones,omitempty"`
}

// ResourceConfigForGroup returns the resource config for the given flavor group name,
// falling back to the "*" catch-all if no exact match exists.
func (c APIConfig) ResourceConfigForGroup(groupName string) FlavorGroupResourcesConfig {
	return ResourceConfigForGroup(c.FlavorGroupResourceConfig, groupName)
}

func DefaultAPIConfig() APIConfig {
	return APIConfig{
		EnableChangeCommitments: true,
		EnableReportUsage:       true,
		EnableReportCapacity:    true,
		EnableQuotaAPI:          true,
		WatchTimeout:            metav1.Duration{Duration: 10 * time.Second},
		WatchPollInterval:       metav1.Duration{Duration: 500 * time.Millisecond},
	}
}
