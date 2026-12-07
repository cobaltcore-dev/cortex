// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package lib

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"sort"
	"sync"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

var pipelineLog = logf.Log.WithName("scheduler-pipeline")

type FilterWeigherPipeline[RequestType FilterWeigherPipelineRequest] interface {
	// Run the scheduling pipeline with the given request.
	// Call-time options are read from request.GetOptions().
	Run(request RequestType) (PipelineResult, error)
}

// Pipeline of scheduler steps.
type filterWeigherPipeline[RequestType FilterWeigherPipelineRequest] struct {
	// The activation function to use when combining the
	// results of the scheduler steps.
	ActivationFunction
	// The order in which filters are applied, by their step name.
	filtersOrder []string
	// The filters by their name.
	filters map[string]Filter[RequestType]
	// The order in which weighers are applied, by their step name.
	weighersOrder []string
	// The weighers by their name.
	weighers map[string]Weigher[RequestType]
	// Multipliers to apply to weigher outputs.
	weighersMultipliers map[string]float64
	// Monitor to observe the pipeline.
	monitor FilterWeigherPipelineMonitor
}

// Create a new pipeline with filters and weighers contained in the configuration.
func InitNewFilterWeigherPipeline[RequestType FilterWeigherPipelineRequest](
	ctx context.Context,
	client client.Client,
	name string,
	supportedFilters map[string]func() Filter[RequestType],
	confedFilters []v1alpha1.FilterSpec,
	supportedWeighers map[string]func() Weigher[RequestType],
	confedWeighers []v1alpha1.WeigherSpec,
	monitor FilterWeigherPipelineMonitor,
) PipelineInitResult[FilterWeigherPipeline[RequestType]] {

	pipelineMonitor := monitor.SubPipeline(name)

	// Load all filters from the configuration.
	filtersByName := make(map[string]Filter[RequestType], len(confedFilters))
	filtersOrder := []string{}
	filterErrors := make(map[string]error)
	unknownFilters := []string{}
	for _, filterConfig := range confedFilters {
		pipelineLog.V(1).Info("scheduler: configuring filter", "name", filterConfig.Name)
		pipelineLog.V(1).Info("supported:", "filters", slices.Sorted(maps.Keys(supportedFilters)))
		makeFilter, ok := supportedFilters[filterConfig.Name]
		if !ok {
			pipelineLog.Error(nil, "scheduler: unsupported filter", "name", filterConfig.Name)
			unknownFilters = append(unknownFilters, filterConfig.Name)
			continue
		}
		filter := makeFilter()
		filter = validateFilter(filter)
		filter = monitorFilter(filter, filterConfig.Name, pipelineMonitor)
		if err := filter.Init(ctx, client, filterConfig); err != nil {
			pipelineLog.Error(err, "scheduler: failed to initialize filter", "name", filterConfig.Name)
			filterErrors[filterConfig.Name] = errors.New("failed to initialize filter: " + err.Error())
			continue
		}
		filtersByName[filterConfig.Name] = filter
		filtersOrder = append(filtersOrder, filterConfig.Name)
		pipelineLog.V(1).Info("scheduler: added filter", "name", filterConfig.Name)
	}

	// Load all weighers from the configuration.
	weighersByName := make(map[string]Weigher[RequestType], len(confedWeighers))
	weighersMultipliers := make(map[string]float64, len(confedWeighers))
	weighersOrder := []string{}
	weigherErrors := make(map[string]error)
	unknownWeighers := []string{}
	for _, weigherConfig := range confedWeighers {
		pipelineLog.V(1).Info("scheduler: configuring weigher", "name", weigherConfig.Name)
		pipelineLog.V(1).Info("supported:", "weighers", slices.Sorted(maps.Keys(supportedWeighers)))
		makeWeigher, ok := supportedWeighers[weigherConfig.Name]
		if !ok {
			pipelineLog.Error(nil, "scheduler: unsupported weigher", "name", weigherConfig.Name)
			unknownWeighers = append(unknownWeighers, weigherConfig.Name)
			continue
		}
		weigher := makeWeigher()
		// Validate that the weigher doesn't unexpectedly filter out hosts.
		weigher = validateWeigher(weigher)
		weigher = monitorWeigher(weigher, weigherConfig.Name, pipelineMonitor)
		if err := weigher.Init(ctx, client, weigherConfig); err != nil {
			pipelineLog.Error(err, "scheduler: failed to initialize weigher", "name", weigherConfig.Name)
			weigherErrors[weigherConfig.Name] = errors.New("failed to initialize weigher: " + err.Error())
			continue
		}
		weighersByName[weigherConfig.Name] = weigher
		weighersOrder = append(weighersOrder, weigherConfig.Name)
		if weigherConfig.Multiplier == nil {
			weighersMultipliers[weigherConfig.Name] = 1.0
		} else {
			weighersMultipliers[weigherConfig.Name] = *weigherConfig.Multiplier
		}
		pipelineLog.V(1).Info("scheduler: added weigher", "name", weigherConfig.Name)
	}

	return PipelineInitResult[FilterWeigherPipeline[RequestType]]{
		FilterErrors:    filterErrors,
		UnknownFilters:  unknownFilters,
		WeigherErrors:   weigherErrors,
		UnknownWeighers: unknownWeighers,
		Pipeline: &filterWeigherPipeline[RequestType]{
			filtersOrder:        filtersOrder,
			filters:             filtersByName,
			weighersOrder:       weighersOrder,
			weighers:            weighersByName,
			weighersMultipliers: weighersMultipliers,
			monitor:             pipelineMonitor,
		},
	}
}

// Execute filters and collect their activations by step name.
// During this process, the request is mutated to only include the
// remaining hosts.
func (p *filterWeigherPipeline[RequestType]) runFilters(
	traceLog logr.Logger,
	request RequestType,
) (filteredRequest RequestType, stepResults []StepResult) {

	filteredRequest = request
	for _, filterName := range p.filtersOrder {
		filter := p.filters[filterName]
		stepLog := traceLog.WithValues("filter", filterName)
		stepLog.V(1).Info("scheduler: running filter")
		result, err := filter.Run(stepLog, filteredRequest)
		if errors.Is(err, ErrStepSkipped) {
			stepLog.V(1).Info("scheduler: filter skipped")
			continue
		}
		if err != nil {
			stepLog.Error(err, "scheduler: failed to run filter")
			continue
		}
		stepLog.V(1).Info("scheduler: finished filter")
		stepResults = append(stepResults, StepResult{
			StepName:    filterName,
			Activations: result.Activations,
		})
		// Mutate the request to only include the remaining hosts.
		// Assume the resulting request type is the same as the input type.
		filteredRequest = filteredRequest.Filter(result.Activations).(RequestType)
	}
	return filteredRequest, stepResults
}

// Execute weighers and collect their activations by step name.
func (p *filterWeigherPipeline[RequestType]) runWeighers(
	traceLog logr.Logger,
	filteredRequest RequestType,
) map[string]map[string]float64 {

	activationsByStep := map[string]map[string]float64{}
	// Weighers can be run in parallel as they do not modify the request.
	var lock sync.Mutex
	var wg sync.WaitGroup
	for _, weigherName := range p.weighersOrder {
		weigher := p.weighers[weigherName]
		wg.Go(func() {
			stepLog := traceLog.WithValues("weigher", weigherName)
			stepLog.V(1).Info("scheduler: running weigher")
			result, err := weigher.Run(stepLog, filteredRequest)
			if errors.Is(err, ErrStepSkipped) {
				stepLog.V(1).Info("scheduler: weigher skipped")
				return
			}
			if err != nil {
				stepLog.Error(err, "scheduler: failed to run weigher")
				return
			}
			stepLog.V(1).Info("scheduler: finished weigher")
			lock.Lock()
			defer lock.Unlock()
			activationsByStep[weigherName] = result.Activations
		})
	}
	wg.Wait()
	return activationsByStep
}

// Apply an initial weight to the hosts.
//
// Context:
// Openstack schedulers may give us very large (positive/negative) weights such as
// -99,000 or 99,000 (Nova). We want to respect these values, but still adjust them
// to a meaningful value. If the scheduler really doesn't want us to run on a host, it
// should run a filter instead of setting a weight.
func (p *filterWeigherPipeline[RequestType]) normalizeInputWeights(weights map[string]float64) map[string]float64 {
	normalizedWeights := make(map[string]float64, len(weights))
	for hostname, weight := range weights {
		normalizedWeights[hostname] = math.Tanh(weight)
	}
	return normalizedWeights
}

// Apply the step weights to the input weights.
func (p *filterWeigherPipeline[RequestType]) applyWeights(
	traceLog logr.Logger,
	stepWeights map[string]map[string]float64,
	inWeights map[string]float64,
) map[string]float64 {
	// Copy to avoid modifying the original weights.
	outWeights := make(map[string]float64, len(inWeights))
	maps.Copy(outWeights, inWeights)

	// Apply all activations in the strict order defined by the configuration.
	for _, weigherName := range p.weighersOrder {
		weigherActivations, ok := stepWeights[weigherName]
		if !ok {
			// This is ok, since steps can be skipped.
			continue
		}
		multiplier, ok := p.weighersMultipliers[weigherName]
		if !ok {
			multiplier = 1.0
		}
		// This logging will help us validate the weigher multipliers are configured
		// and applied correctly, as well as debug any issues with the weighers outputs.
		if multiplier == 0 {
			traceLog.V(1).Info("weigher multiplier is zero, won't have any effect",
				"weigher", weigherName, "multiplier", multiplier)
		}
		if multiplier < 0 {
			traceLog.V(1).Info("weigher multiplier is negative, inverting weigher behavior",
				"weigher", weigherName, "multiplier", multiplier)
		}
		outWeights = p.Apply(outWeights, weigherActivations, multiplier)
	}
	return outWeights
}

// Sort the hosts by their weights.
func (s *filterWeigherPipeline[RequestType]) sortHostsByWeights(weights map[string]float64) []string {
	// Sort the hosts (keys) by their weights. Collect into a non-nil slice so
	// an empty weights map yields [] rather than nil, ensuring OrderedHosts is
	// never nil (which would serialize to null in the external scheduler API).
	hosts := make([]string, 0, len(weights))
	hosts = append(hosts, slices.Collect(maps.Keys(weights))...)
	sort.Slice(hosts, func(i, j int) bool {
		return weights[hosts[i]] > weights[hosts[j]]
	})
	return hosts
}

// Evaluate the pipeline and return a list of hosts in order of preference.
func (p *filterWeigherPipeline[RequestType]) Run(request RequestType) (PipelineResult, error) {
	opts := request.GetOptions()
	if err := opts.Validate(); err != nil {
		return PipelineResult{}, err
	}
	traceLog := pipelineLog.WithValues(request.GetTraceLogArgs()...)

	hostsIn := request.GetHosts()
	traceLog.V(1).Info("scheduler: starting pipeline", "hosts", hostsIn)

	// Normalize the input weights so we can apply step weights meaningfully.
	// Only do this if there are weighers to combine with: tanh saturates large
	// inputs (e.g. Nova's 50/55/60) to ~1.0, which would destroy the original
	// ordering. With no weighers configured, the normalized map flows straight
	// to the sort, so we must keep the raw values to preserve that ordering.
	var inWeights map[string]float64
	if len(p.weighers) > 0 {
		inWeights = p.normalizeInputWeights(request.GetWeights())
	} else {
		inWeights = maps.Clone(request.GetWeights())
	}
	traceLog.V(1).Info("scheduler: input weights", "weights", inWeights)

	// Run filters first to reduce the number of hosts.
	// Any weights assigned to filtered out hosts are ignored.
	filteredRequest, filterStepResults := p.runFilters(traceLog, request)
	traceLog.V(1).Info(
		"scheduler: finished filters",
		"remainingHosts", filteredRequest.GetHosts(),
	)

	// Run weighers on the filtered hosts.
	remainingWeights := make(map[string]float64, len(filteredRequest.GetHosts()))
	for _, host := range filteredRequest.GetHosts() {
		remainingWeights[host] = inWeights[host]
	}
	stepWeights := p.runWeighers(traceLog, filteredRequest)
	outWeights := p.applyWeights(traceLog, stepWeights, remainingWeights)
	traceLog.V(1).Info("scheduler: output weights", "weights", outWeights)

	hosts := p.sortHostsByWeights(outWeights)
	traceLog.V(1).Info("scheduler: sorted hosts", "hosts", hosts)

	if opts.MaxCandidates > 0 && len(hosts) > opts.MaxCandidates {
		trimmed := hosts[opts.MaxCandidates:]
		hosts = hosts[:opts.MaxCandidates]
		traceLog.V(1).Info("scheduler: trimmed candidate list to max",
			"maxCandidates", opts.MaxCandidates,
			"kept", hosts,
			"trimmed", trimmed)
		// Drop trimmed hosts from outWeights so AggregatedOutWeights stays consistent.
		kept := make(map[string]struct{}, len(hosts))
		for _, h := range hosts {
			kept[h] = struct{}{}
		}
		for host := range outWeights {
			if _, ok := kept[host]; !ok {
				delete(outWeights, host)
			}
		}
	}

	// Collect some metrics about the pipeline execution.
	go p.monitor.observePipelineResult(request, hosts)

	// Report the run on the happy path: which filter removed which hosts, how
	// many hosts remain, and the raw final weights (for later debugging).
	filterNames := make(map[string]struct{}, len(p.filtersOrder))
	for _, name := range p.filtersOrder {
		filterNames[name] = struct{}{}
	}
	traceLog.Info("scheduler: pipeline finished",
		"hostsIn", len(hostsIn),
		"hostsOut", len(hosts),
		"remainingHosts", hosts,
		"filteredOut", filterRemovals(hostsIn, filterStepResults, filterNames),
		"weights", outWeights,
	)

	// Build step results from filters and weighers.
	stepResults := filterStepResults
	for _, weigherName := range p.weighersOrder {
		activations, ok := stepWeights[weigherName]
		if !ok {
			continue
		}
		stepResults = append(stepResults, StepResult{
			StepName:    weigherName,
			Activations: activations,
		})
	}

	result := PipelineResult{
		RawInWeights:         request.GetWeights(),
		NormalizedInWeights:  inWeights,
		StepResults:          stepResults,
		AggregatedOutWeights: outWeights,
		OrderedHosts:         hosts,
	}
	if len(hosts) > 0 {
		result.TargetHost = &hosts[0]
	}
	return result, nil
}

// filterRemovals attributes each removed host to the filter that dropped it.
//
// A filter step's activations contain exactly the hosts that survived it, so a
// host still present in the running set but absent from a filter's activations
// was removed by that filter. The running set is narrowed step by step. Only
// filter steps (names in filterNames) are considered — weigher steps keep every
// host and so never drop any. Filters that removed nothing are omitted from the
// result, and each removed-host list is sorted for stable output.
func filterRemovals(hostsIn []string, stepResults []StepResult, filterNames map[string]struct{}) map[string][]string {
	remaining := make(map[string]struct{}, len(hostsIn))
	for _, host := range hostsIn {
		remaining[host] = struct{}{}
	}
	removals := map[string][]string{}
	for _, step := range stepResults {
		if _, isFilter := filterNames[step.StepName]; !isFilter {
			continue
		}
		var removed []string
		for host := range remaining {
			if _, survived := step.Activations[host]; !survived {
				removed = append(removed, host)
			}
		}
		if len(removed) == 0 {
			continue
		}
		for _, host := range removed {
			delete(remaining, host)
		}
		slices.Sort(removed)
		removals[step.StepName] = removed
	}
	return removals
}
