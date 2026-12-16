// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	api "github.com/cobaltcore-dev/cortex/api/external/nova"

	"github.com/cobaltcore-dev/cortex/internal/scheduling/compute"
	scheduling "github.com/cobaltcore-dev/cortex/internal/scheduling/lib"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/nova/crs"
	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Custom configuration for the Nova external scheduler api.
type HTTPAPIConfig struct {
	// NovaLimitHostsToRequest, if true, will filter the Nova scheduler response
	// to only include hosts that were in the original request.
	NovaLimitHostsToRequest bool `json:"novaLimitHostsToRequest,omitempty"`
	// ForcedDestinationEnabled toggles replicating Nova's forced-destination
	// behavior (force_hosts/force_nodes skip the scheduling pipeline and
	// filters). Defaults to true when unset; set to false to disable and let
	// forced requests flow through the normal pipeline instead.
	ForcedDestinationEnabled *bool `json:"forcedDestinationEnabled,omitempty"`
}

// forcedDestinationEnabled reports whether the forced-destination behavior is
// enabled. It defaults to true when the config value is unset.
func (c HTTPAPIConfig) forcedDestinationEnabled() bool {
	return c.ForcedDestinationEnabled == nil || *c.ForcedDestinationEnabled
}

type HTTPAPI interface {
	// Bind the server handlers.
	Init(*http.ServeMux)
	// Handle a Nova external-scheduler request.
	NovaExternalScheduler(http.ResponseWriter, *http.Request)
}

// runner is the subset of compute.Placement the HTTP API depends on. It is an
// interface so the handler can be unit-tested with a mock. *compute.Placement
// satisfies it.
type runner interface {
	Run(ctx context.Context, req compute.PlacementRequest, pre compute.PreHook, post compute.PostHook) (compute.PlacementResult, error)
	RunWithoutLock(ctx context.Context, req compute.PlacementRequest, pre compute.PreHook, post compute.PostHook) (compute.PlacementResult, error)
	Locked(ctx context.Context, fn func(ctx context.Context) error) error
}

// FailoverHostMatcher pins an evacuation's gang target to a failover host
// reservation after the pipeline runs, marking the matching reservation InUse so
// subsequent evacuations from the same source land on the same target. It is run
// under the scheduler lock. Implemented by
// reservations/failoverhost.Matcher; an interface here so the handler can be
// unit-tested and nova need not import failoverhost at the call site.
type FailoverHostMatcher interface {
	// ConfirmAndMarkInUse marks the failover host reservation selected for the
	// request's source host InUse, but only when it is the pipeline's top
	// candidate. It does not change the candidate list.
	ConfirmAndMarkInUse(ctx context.Context, request api.ExternalSchedulerRequest, orderedHosts []string) error
}

type httpAPI struct {
	monitor         scheduling.APIMonitor
	scheduler       runner
	vmHandler       *VirtualMachineHandler
	azResolver      AZResolver
	crRecorder      crs.Recorder
	featureGates    FeatureGates
	config          HTTPAPIConfig
	failoverMatcher FailoverHostMatcher
}

// NewAPI builds the Nova external-scheduler HTTP API. It calls the shared
// compute.Placement directly. For KVM, VM-resource creation, committed-resource
// tracking and failover-host pinning run after the placement, under the
// scheduler's lock; other hypervisors get read-only recommendations.
// failoverMatcher may be nil, in which case no failover-host pinning is applied.
func NewAPI(
	config HTTPAPIConfig,
	scheduler *compute.Placement,
	vmHandler *VirtualMachineHandler,
	azResolver AZResolver,
	crRecorder crs.Recorder,
	featureGates FeatureGates,
	failoverMatcher FailoverHostMatcher,
) HTTPAPI {

	return &httpAPI{
		monitor:         scheduling.NewSchedulerMonitor(),
		scheduler:       scheduler,
		vmHandler:       vmHandler,
		azResolver:      azResolver,
		crRecorder:      crRecorder,
		featureGates:    featureGates,
		config:          config,
		failoverMatcher: failoverMatcher,
	}
}

// Init the API mux and bind the handlers.
func (httpAPI *httpAPI) Init(mux *http.ServeMux) {
	metrics.Registry.MustRegister(&httpAPI.monitor)
	mux.HandleFunc("/scheduler/nova/external", httpAPI.NovaExternalScheduler)
}

// Check if the scheduler can run based on the request data.
// Note: messages returned here are user-facing and should not contain internal details.
func (httpAPI *httpAPI) canRunScheduler(requestData api.ExternalSchedulerRequest) (ok bool, reason string) {
	// Check that all hosts have a weight.
	for _, host := range requestData.Hosts {
		if _, ok := requestData.Weights[host.ComputeHost]; !ok {
			return false, "missing weight for host"
		}
	}
	// Check that all weights are assigned to a host in the request.
	vmHostNames := make(map[string]bool)
	for _, host := range requestData.Hosts {
		vmHostNames[host.ComputeHost] = true
	}
	for vmHost := range requestData.Weights {
		if _, ok := vmHostNames[vmHost]; !ok {
			return false, "weight assigned to unknown host"
		}
	}
	return true, ""
}

// Infer the pipeline name based on the request data.
// Note that the pipelines provided here need to be created in the cluster.
// See also the helm/cortex-nova bundle.
func (httpAPI *httpAPI) inferPipelineName(requestData api.ExternalSchedulerRequest) (string, error) {
	hvType, err := requestData.GetHypervisorType()
	if err != nil {
		schedulerLog.Error(err, "failed to determine hypervisor type, cannot infer pipeline name")
		return "", errors.New("failed to determine hypervisor type from request data")
	}
	flavorType, err := requestData.GetFlavorType()
	if err != nil {
		schedulerLog.Error(err, "failed to determine flavor type, cannot infer pipeline name")
		return "", errors.New("failed to determine flavor type from request data")
	}
	switch hvType {
	case api.HypervisorTypeCH, api.HypervisorTypeQEMU:
		switch flavorType {
		case api.FlavorTypeHANA:
			return "kvm-hana-bin-packing", nil
		default:
			return "kvm-general-purpose-load-balancing", nil
		}
	case api.HypervisorTypeVMware:
		switch flavorType {
		case api.FlavorTypeHANA:
			return "vmware-hana-bin-packing", nil
		default:
			return "vmware-general-purpose-load-balancing", nil
		}
	default:
		return "", fmt.Errorf("unsupported hypervisor_type: %s", hvType)
	}
}

// Limit the external scheduler response to the hosts provided in the  external
// scheduler request. i.e. don't provide new hosts that weren't in the request,
// since the Nova scheduler won't know how to handle them.
//
// Background: Nova schedules on a list of HostStates, which is an internal
// object used by Nova to represent hypervisors. When cortex responds with
// a list of sorted compute host names, Nova will match those back to the
// HostStates it has, and if it finds a host name that wasn't in the original
// list, it will throw an error and fail the scheduling request.
func limitHostsToRequest(request api.ExternalSchedulerRequest, hosts []string) []string {
	hostSet := make(map[string]bool, len(request.Hosts))
	for _, host := range request.Hosts {
		hostSet[host.ComputeHost] = true
	}
	var limited []string
	for _, host := range hosts {
		if hostSet[host] {
			limited = append(limited, host)
		} else {
			schedulerLog.V(1).Info("filtering out host from response since it wasn't in the request",
				"host", host, "inRequest", request.Hosts)
		}
	}
	return limited
}

// Handle the POST request from the Nova scheduler.
// The request contains a spec of the vm to be scheduled, a list of hosts,
// and a map of weights that were calculated by the Nova weigher pipeline.
// The response contains an ordered list of hosts that the vm should be
// scheduled on.
func (httpAPI *httpAPI) NovaExternalScheduler(w http.ResponseWriter, r *http.Request) {
	c := httpAPI.monitor.Callback(w, r, "/scheduler/nova/external")

	// Exit early if the request method is not POST.
	if r.Method != http.MethodPost {
		internalErr := fmt.Errorf("invalid request method: %s", r.Method)
		c.Respond(logr.Logger{}, http.StatusMethodNotAllowed, internalErr, "invalid request method")
		return
	}

	// Ensure body is closed after reading.
	defer r.Body.Close()

	// If configured, log out the complete request body.
	body, err := io.ReadAll(r.Body)
	if err != nil {
		c.Respond(logr.Logger{}, http.StatusInternalServerError, err, "failed to read request body")
		return
	}
	var requestData api.ExternalSchedulerRequest
	// Copy the raw body to a io.Reader for json deserialization.
	cp := body
	reader := bytes.NewReader(cp)
	if err := json.NewDecoder(reader).Decode(&requestData); err != nil {
		c.Respond(logr.Logger{}, http.StatusBadRequest, err, "failed to decode request body")
		return
	}
	logger := schedulerLog.WithValues(requestData.GetTraceLogArgs()...)
	logger.Info("handling POST request", "url", "/scheduler/nova/external", "body", string(body))

	// Replicate Nova's forced-destination behavior: when the request is forced
	// onto specific hosts/nodes (force_hosts/force_nodes) and no _nova_check_type
	// is set, Nova skips its filters entirely. We do the same here and return
	// only the forced hosts, bypassing pipeline inference and execution.
	// This must run before canRunScheduler because Nova may not send weights
	// for forced-destination requests.
	forced := httpAPI.config.forcedDestinationEnabled() && requestData.IsForcedDestination()
	if !forced {
		if ok, reason := httpAPI.canRunScheduler(requestData); !ok {
			internalErr := fmt.Errorf("cannot run scheduler: %s", reason)
			c.Respond(logger, http.StatusBadRequest, internalErr, reason)
			return
		}
		// If the pipeline name is not set, infer it from the request data.
		if requestData.Pipeline == "" {
			requestData.Pipeline, err = httpAPI.inferPipelineName(requestData)
			if err != nil {
				c.Respond(logger, http.StatusBadRequest, err, err.Error())
				return
			}
			logger.Info("inferred pipeline name", "pipeline", requestData.Pipeline)
		}
	}

	intent, err := requestData.GetIntent()
	if err != nil {
		// Just log this in case the intent cannot be determined, but continue processing.
		logger.V(1).Info("found no request intent (intended for initial placements)")
		intent = api.CreateIntent
	}

	ctx := ctrl.LoggerInto(r.Context(), logger)
	// Translate the Nova wire request into the typed pipeline request.
	schedReq := ToSchedulerRequest(requestData, intent, requestData.Pipeline)

	// Cortex only owns resources for KVM VMs; for all non-KVM requests (VMware,
	// or unresolved hypervisor type) it acts as a read-only recommender.
	var result compute.PlacementResult
	if schedReq.HypervisorFamily == api.HypervisorFamilyKVM {
		result, err = httpAPI.placeKVM(ctx, requestData, schedReq, forced)
	} else {
		result, err = httpAPI.recommend(ctx, requestData, schedReq, forced)
	}
	if err != nil {
		c.Respond(logger, http.StatusInternalServerError, err, fmt.Sprintf("failed to process scheduling decision: %v", err))
		return
	}
	// Log the human-readable explanation of the run as a persistent record for
	// later debugging: which filter removed which hosts and how the weighers
	// ranked the survivors.
	logger.Info("scheduler: pipeline finished", "explanation", scheduling.GenerateExplanation(&result, nil))
	hosts := result.OrderedHosts
	if httpAPI.config.NovaLimitHostsToRequest {
		hosts = limitHostsToRequest(requestData, hosts)
		logger.Info("limited hosts to request",
			"hosts", hosts, "originalHosts", result.OrderedHosts)
	}
	// Ensure we always return an array, never null. Nova's schema requires
	// hosts to be an array, and a nil slice would serialize to null.
	if hosts == nil {
		hosts = []string{}
	}
	response := api.ExternalSchedulerResponse{Hosts: hosts}
	w.Header().Set("Content-Type", "application/json")
	if err = json.NewEncoder(w).Encode(response); err != nil {
		c.Respond(logger, http.StatusInternalServerError, err, "failed to encode response")
		return
	}
	c.Respond(logger, http.StatusOK, nil, "Success")
}

// recommend returns the forced destination, or else ranks the hosts with the
// pipeline. It writes nothing and does not take the scheduler lock.
func (httpAPI *httpAPI) recommend(ctx context.Context, request api.ExternalSchedulerRequest, schedReq compute.PlacementRequest, forced bool) (compute.PlacementResult, error) {
	if forced {
		return forcedResult(ctx, request), nil
	}
	return httpAPI.scheduler.RunWithoutLock(ctx, schedReq, nil, nil)
}

// placeKVM places a KVM VM (forced destination or pipeline run) and records the
// placement on the cortex-owned resources, both under the scheduler lock so
// that subsequent placements observe it.
func (httpAPI *httpAPI) placeKVM(ctx context.Context, request api.ExternalSchedulerRequest, schedReq compute.PlacementRequest, forced bool) (compute.PlacementResult, error) {
	if forced {
		result := forcedResult(ctx, request)
		httpAPI.resolveLocation(ctx, &schedReq, result.TargetHost)
		return result, httpAPI.scheduler.Locked(ctx, func(ctx context.Context) error {
			return httpAPI.recordPlacement(ctx, request, schedReq, result, nil)
		})
	}
	httpAPI.resolveLocation(ctx, &schedReq, nil)
	return httpAPI.scheduler.Run(ctx, schedReq, nil, func(ctx context.Context, schedReq compute.PlacementRequest, result compute.PlacementResult, runErr error) error {
		return httpAPI.recordPlacement(ctx, request, schedReq, result, runErr)
	})
}

// resolveLocation settles the VM's region/AZ up front and writes them onto the
// request, so the AZ filter and VM creation share one decided location instead
// of inferring it from the winning host. A forced host is already decided, so
// the VM is located wherever its hypervisor is. Non-fatal: on failure we proceed
// with the request's original location (mandatory VM creation still fails
// later if it needs one).
func (httpAPI *httpAPI) resolveLocation(ctx context.Context, schedReq *compute.PlacementRequest, forcedHost *string) {
	var err error
	if forcedHost != nil {
		err = httpAPI.azResolver.ResolveHost(ctx, schedReq, *forcedHost)
	} else {
		err = httpAPI.azResolver.Resolve(ctx, schedReq)
	}
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to resolve region/availability zone, continuing with request as-is")
	}
}

// forcedResult builds the placement result for a forced destination, which
// bypasses the pipeline: the forced hosts in request order.
func forcedResult(ctx context.Context, request api.ExternalSchedulerRequest) compute.PlacementResult {
	hosts := request.ForcedHosts()
	ctrl.LoggerFrom(ctx).Info("forced destination request, skipping filters", "hosts", hosts)
	result := compute.PlacementResult{OrderedHosts: hosts}
	if len(hosts) > 0 {
		result.TargetHost = &hosts[0]
	}
	return result
}

// recordPlacement maintains the cortex-owned resources of a KVM placement: the
// VM resource, committed-resource slots and failover host reservations. It must
// run under the scheduler lock. A failed pipeline run (runErr) is recorded on
// the VM resource only and then returned as-is.
func (httpAPI *httpAPI) recordPlacement(ctx context.Context, request api.ExternalSchedulerRequest, schedReq compute.PlacementRequest, result compute.PlacementResult, runErr error) error {
	log := ctrl.LoggerFrom(ctx)
	// VM-resource creation.
	switch {
	case request.Options.ReadOnly:
		log.V(1).Info("skipping virtual machine creation, request is read-only", "instanceUUID", request.Spec.Data.InstanceUUID)
	case !httpAPI.featureGates.VirtualMachineCreation:
		log.V(1).Info("skipping virtual machine creation, feature gate disabled", "instanceUUID", request.Spec.Data.InstanceUUID)
	default:
		if err := httpAPI.vmHandler.Upsert(ctx, result, request, schedReq, schedReq.Intent, runErr); err != nil {
			if httpAPI.featureGates.VirtualMachineCreationMandatory {
				return errors.Join(runErr, fmt.Errorf("failed to upsert virtual machine resource: %w", err))
			}
			// Non-fatal: the virtual machine resource is best effort.
			log.Error(err, "failed to upsert virtual machine resource", "instanceUUID", request.Spec.Data.InstanceUUID)
		}
	}
	if runErr != nil {
		return runErr
	}
	// Committed-resource tracking.
	if httpAPI.featureGates.CommittedResourceTracking && !request.Options.SkipCommittedResourceTracking {
		if result.TargetHost != nil {
			httpAPI.crRecorder.RecordPlacement(ctx, result, schedReq.Intent, request)
		} else {
			httpAPI.crRecorder.RecordNoHostFound(ctx, schedReq.Intent, request)
		}
	}
	// Failover-host pinning. Mark the failover host reservation selected for
	// an evacuation InUse, pinning the source->target relationship for
	// gang-evacuation. The candidate shaping (removing other reserved hosts,
	// lifting the selected target to the front) is already done inside the
	// pipeline by the filter_failover_host filter and weigher_failover_host
	// weigher; this only performs the serialized InUse write. It runs under
	// the scheduler lock so the write is visible to subsequent evacuations from
	// the same source. Read-only runs (probes, capacity checks) never pin.
	if httpAPI.failoverMatcher != nil && !request.Options.ReadOnly {
		if err := httpAPI.failoverMatcher.ConfirmAndMarkInUse(ctx, request, result.OrderedHosts); err != nil {
			return fmt.Errorf("failover host matcher failed: %w", err)
		}
	}
	return nil
}
