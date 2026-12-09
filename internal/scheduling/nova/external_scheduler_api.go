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
	"slices"

	api "github.com/cobaltcore-dev/cortex/api/external/nova"
	"github.com/cobaltcore-dev/cortex/api/v1alpha1"

	"github.com/cobaltcore-dev/cortex/internal/scheduling/compute"
	scheduling "github.com/cobaltcore-dev/cortex/internal/scheduling/lib"
	"github.com/cobaltcore-dev/cortex/internal/scheduling/nova/crs"
	"github.com/go-logr/logr"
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
}

// FailoverHostMatcher pins an evacuation's gang target to a failover host
// reservation after the pipeline runs, marking the matching reservation InUse so
// subsequent evacuations from the same source land on the same target. It is run
// as a post-hook, under the scheduler lock. Implemented by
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
// compute.Placement directly; VM-resource creation, committed-resource tracking
// and failover-host pinning run as post-hooks after the pipeline, under the
// scheduler's lock. failoverMatcher may be nil, in which case no failover-host
// pinning is applied.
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

// shouldUpsertVM reports whether the scheduling outcome of the request should be
// recorded on a VirtualMachine resource.
func (httpAPI *httpAPI) shouldUpsertVM(logger logr.Logger, requestData api.ExternalSchedulerRequest, schedReq compute.PlacementRequest, intent v1alpha1.SchedulingIntent) bool {
	instanceUUID := requestData.Spec.Data.InstanceUUID
	switch {
	case requestData.Options.ReadOnly:
		logger.V(1).Info("skipping virtual machine creation, request is read-only", "instanceUUID", instanceUUID)
	case !httpAPI.featureGates.VirtualMachineCreation:
		logger.V(1).Info("skipping virtual machine creation, feature gate disabled", "instanceUUID", instanceUUID)
	case !slices.Contains(api.NovaIntents, intent):
		logger.V(1).Info("skipping virtual machine creation, intent not triggered by Nova", "instanceUUID", instanceUUID, "intent", intent)
	case schedReq.HypervisorFamily != api.HypervisorFamilyKVM:
		logger.V(1).Info("skipping virtual machine creation, unsupported hypervisor type", "instanceUUID", instanceUUID)
	default:
		return true
	}
	return false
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
	if httpAPI.config.forcedDestinationEnabled() && requestData.IsForcedDestination() {
		hosts := requestData.ForcedHosts()
		logger.Info("forced destination request, skipping filters", "hosts", hosts)
		response := api.ExternalSchedulerResponse{Hosts: hosts}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(response); err != nil {
			c.Respond(logger, http.StatusInternalServerError, err, "failed to encode response")
			return
		}
		c.Respond(logger, http.StatusOK, nil, "Success")
		return
	}

	if ok, reason := httpAPI.canRunScheduler(requestData); !ok {
		internalErr := fmt.Errorf("cannot run scheduler: %s", reason)
		c.Respond(logger, http.StatusBadRequest, internalErr, reason)
		return
	}

	// If the pipeline name is not set, infer it from the request data.
	if requestData.Pipeline == "" {
		var err error
		requestData.Pipeline, err = httpAPI.inferPipelineName(requestData)
		if err != nil {
			c.Respond(logger, http.StatusBadRequest, err, err.Error())
			return
		}
		logger.Info("inferred pipeline name", "pipeline", requestData.Pipeline)
	}

	intent, err := requestData.GetIntent()
	if err != nil {
		// Just log this in case the intent cannot be determined, but continue processing.
		logger.V(1).Info("found no request intent (intended for initial placements)")
		intent = api.CreateIntent
	}

	ctx := r.Context()

	// Translate the Nova wire request into the typed pipeline request.
	schedReq := ToSchedulerRequest(requestData, intent, requestData.Pipeline)

	// Settle the VM's region/AZ up front and write them onto the request, so the
	// AZ filter and VM creation share one decided location instead of inferring
	// it from the winning host. Non-fatal: on failure we proceed with the
	// request's original location (mandatory VM creation still fails later if it
	// needs one).
	if err := httpAPI.azResolver.Resolve(ctx, &schedReq); err != nil {
		logger.Error(err, "failed to resolve region/availability zone, continuing with request as-is")
	}

	// Side effects run as a single post-hook after the pipeline, under the
	// scheduler lock. It operates on the Nova wire request (which carries the
	// fields the VM resource and CR tracking need) plus the typed result.
	postHook := func(ctx context.Context, schedReq compute.PlacementRequest, result compute.PlacementResult, runErr error) error {
		// VM-resource creation, also for failed schedulings so they can be
		// debugged from the VM resource.
		if httpAPI.shouldUpsertVM(logger, requestData, schedReq, intent) {
			if upsertErr := httpAPI.vmHandler.Upsert(ctx, result, runErr, requestData, schedReq, intent); upsertErr != nil {
				// Only a successful placement depends on its VM resource. A
				// failed scheduling is answered the same way regardless.
				placed := runErr == nil && result.TargetHost != nil
				if placed && httpAPI.featureGates.VirtualMachineCreationMandatory {
					return fmt.Errorf("failed to upsert virtual machine resource: %w", upsertErr)
				}
				// Non-fatal: the placement decision itself stands.
				logger.Error(upsertErr, "failed to upsert virtual machine resource", "instanceUUID", requestData.Spec.Data.InstanceUUID)
			}
		}
		if runErr != nil {
			return runErr
		}
		// Committed-resource tracking.
		if httpAPI.featureGates.CommittedResourceTracking && !requestData.Options.SkipCommittedResourceTracking {
			if result.TargetHost != nil {
				httpAPI.crRecorder.RecordPlacement(ctx, result, intent, requestData)
			} else {
				httpAPI.crRecorder.RecordNoHostFound(ctx, intent, requestData)
			}
		}
		// Failover-host pinning. Mark the failover host reservation selected for
		// an evacuation InUse, pinning the source->target relationship for
		// gang-evacuation. The candidate shaping (removing other reserved hosts,
		// lifting the selected target to the front) is already done inside the
		// pipeline by the filter_failover_host filter and weigher_failover_host
		// weigher; this only performs the serialized InUse write. It runs under
		// the scheduler lock (write runs only) so the write is visible to
		// subsequent evacuations from the same source. Read-only runs (probes,
		// capacity checks) never pin.
		if httpAPI.failoverMatcher != nil && !requestData.Options.ReadOnly {
			if mErr := httpAPI.failoverMatcher.ConfirmAndMarkInUse(ctx, requestData, result.OrderedHosts); mErr != nil {
				return fmt.Errorf("failover host matcher failed: %w", mErr)
			}
		}
		return nil
	}

	result, err := httpAPI.scheduler.Run(ctx, schedReq, nil, postHook)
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
