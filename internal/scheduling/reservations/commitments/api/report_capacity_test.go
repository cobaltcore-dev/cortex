// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sapcc/go-api-declarations/liquid"
	"k8s.io/apimachinery/pkg/api/resource"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	commitments "github.com/cobaltcore-dev/cortex/internal/scheduling/reservations/commitments"
)

const gib = 1024 * 1024 * 1024

// defaultCapacityConfig enables all three resource types for all groups.
var defaultCapacityConfig = commitments.APIConfig{
	FlavorGroupResourceConfig: map[string]commitments.FlavorGroupResourcesConfig{
		"*": {
			RAM:       commitments.RAMResourceTypeConfig{HasCapacity: true},
			Cores:     commitments.ResourceTypeConfig{HasCapacity: true},
			Instances: commitments.ResourceTypeConfig{HasCapacity: true},
		},
	},
}

func newCalc(t *testing.T, cfg commitments.APIConfig, objs ...client.Object) *commitments.CapacityCalculator {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return commitments.NewCapacityCalculator(
		fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
			WithStatusSubresource(&v1alpha1.FlavorGroupCapacity{}).Build(),
		cfg,
	)
}

func reportFor(t *testing.T, calc *commitments.CapacityCalculator) liquid.ServiceCapacityReport {
	t.Helper()
	report, err := calc.CalculateCapacity(context.Background(),
		liquid.ServiceCapacityRequest{AllAZs: []liquid.AvailabilityZone{"az-one"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return report
}

func assertCap(t *testing.T, report liquid.ServiceCapacityReport, resource string, want uint64) {
	t.Helper()
	az := report.Resources[liquid.ResourceName(resource)].PerAZ["az-one"]
	if az.Capacity != want {
		t.Errorf("%s: capacity = %d, want %d", resource, az.Capacity, want)
	}
	if az.Usage.IsSome() {
		t.Errorf("%s: usage = %v, want None (Limes derives usage from report-usage)", resource, az.Usage)
	}
}

func TestHandleReportCapacity(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api := NewAPIWithConfig(
		fake.NewClientBuilder().WithScheme(scheme).WithObjects(createEmptyFlavorGroupKnowledge()).Build(),
		commitments.APIConfig{EnableReportCapacity: true, FlavorGroupResourceConfig: defaultCapacityConfig.FlavorGroupResourceConfig},
		nil,
	)

	tests := []struct {
		name           string
		method         string
		body           any
		expectedStatus int
	}{
		{name: "POST succeeds", method: http.MethodPost, body: liquid.ServiceCapacityRequest{}, expectedStatus: http.StatusOK},
		{name: "POST with empty body succeeds", method: http.MethodPost, body: nil, expectedStatus: http.StatusOK},
		{name: "GET fails", method: http.MethodGet, body: nil, expectedStatus: http.StatusMethodNotAllowed},
		{name: "PUT fails", method: http.MethodPut, body: nil, expectedStatus: http.StatusMethodNotAllowed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req *http.Request
			if tt.body != nil {
				bodyBytes, err := json.Marshal(tt.body)
				if err != nil {
					t.Fatal(err)
				}
				req = httptest.NewRequest(tt.method, "/commitments/v1/report-capacity", bytes.NewReader(bodyBytes))
			} else {
				req = httptest.NewRequest(tt.method, "/commitments/v1/report-capacity", http.NoBody)
			}
			rr := httptest.NewRecorder()
			api.HandleReportCapacity(rr, req.WithContext(context.Background()))
			if rr.Code != tt.expectedStatus {
				t.Errorf("status = %d, want %d", rr.Code, tt.expectedStatus)
			}
		})
	}
}

// TestCapacityCalculator_FixedRatio_RendersSlots: a fixed-ratio group reports _instances = _ram =
// Slots and _cores = Slots × cores-per-slot (the smallest flavor's 8 vCPUs). Raw Resources are
// ignored on this path (a fixed-ratio host can't hold a fractional instance).
func TestCapacityCalculator_FixedRatio_RendersSlots(t *testing.T) {
	crd := fgcAttributed(1000, 0, 0, true)
	report := reportFor(t, newCalc(t, defaultCapacityConfig, createTestFlavorGroupKnowledge(t), crd))
	assertCap(t, report, "hw_version_test-group_instances", 1000)
	assertCap(t, report, "hw_version_test-group_ram", 1000)
	assertCap(t, report, "hw_version_test-group_cores", 1000*8)
}

// TestCapacityCalculator_VariableRatio_RendersRaw: a variable-ratio group reports raw memory
// (÷ RAM unit) and raw cores, independent of the smallest flavor's ratio; _instances uses Slots.
func TestCapacityCalculator_VariableRatio_RendersRaw(t *testing.T) {
	const ramUnitGiB = 2
	cfg := commitments.APIConfig{
		FlavorGroupResourceConfig: map[string]commitments.FlavorGroupResourcesConfig{
			"*": {
				RAM:       commitments.RAMResourceTypeConfig{HasCapacity: true, RAMUnitGiB: ramUnitGiB},
				Cores:     commitments.ResourceTypeConfig{HasCapacity: true},
				Instances: commitments.ResourceTypeConfig{HasCapacity: true},
			},
		},
	}
	// raw 20 GiB / 2 GiB unit = 10; cores 90 raw; 5 slots.
	crd := fgcAttributed(5, 20*gib, 90, true)
	report := reportFor(t, newCalc(t, cfg, createVariableRatioFlavorGroupKnowledge(t, 2048), crd))
	assertCap(t, report, "hw_version_test-group_ram", 10)
	assertCap(t, report, "hw_version_test-group_cores", 90)
	assertCap(t, report, "hw_version_test-group_instances", 5)
}

// TestCapacityCalculator_NotReady: a not-ready CRD yields ErrCapacityNotReady rather than stale data.
func TestCapacityCalculator_NotReady(t *testing.T) {
	crd := fgcAttributed(1000, 0, 0, false)
	calc := newCalc(t, defaultCapacityConfig, createTestFlavorGroupKnowledge(t), crd)
	_, err := calc.CalculateCapacity(context.Background(),
		liquid.ServiceCapacityRequest{AllAZs: []liquid.AvailabilityZone{"az-one"}})
	if !errors.Is(err, commitments.ErrCapacityNotReady) {
		t.Fatalf("expected ErrCapacityNotReady, got %v", err)
	}
}

// TestCapacityCalculator_MissingCRD_ZeroCapacity: an AZ with no FlavorGroupCapacity reports zero.
func TestCapacityCalculator_MissingCRD_ZeroCapacity(t *testing.T) {
	report := reportFor(t, newCalc(t, defaultCapacityConfig, createTestFlavorGroupKnowledge(t)))
	assertCap(t, report, "hw_version_test-group_instances", 0)
	assertCap(t, report, "hw_version_test-group_ram", 0)
	assertCap(t, report, "hw_version_test-group_cores", 0)
}

// fgcAttributed builds a FlavorGroupCapacity for test-group/az-one carrying the given attribution.
func fgcAttributed(slots, memBytes, cores int64, ready bool) *v1alpha1.FlavorGroupCapacity {
	cond := v1.ConditionTrue
	if !ready {
		cond = v1.ConditionFalse
	}
	return &v1alpha1.FlavorGroupCapacity{
		ObjectMeta: v1.ObjectMeta{Name: "test-group-az-one"},
		Spec:       v1alpha1.FlavorGroupCapacitySpec{FlavorGroup: "test-group", AvailabilityZone: "az-one"},
		Status: v1alpha1.FlavorGroupCapacityStatus{
			Attributed: &v1alpha1.AttributedCapacity{
				Slots: slots,
				Resources: map[string]resource.Quantity{
					string(v1alpha1.CommittedResourceTypeMemory): *resource.NewQuantity(memBytes, resource.BinarySI),
					string(v1alpha1.CommittedResourceTypeCores):  *resource.NewQuantity(cores, resource.DecimalSI),
				},
			},
			Conditions: []v1.Condition{{Type: v1alpha1.FlavorGroupCapacityConditionReady, Status: cond}},
		},
	}
}

func createEmptyFlavorGroupKnowledge() *v1alpha1.Knowledge {
	raw, err := v1alpha1.BoxFeatureList([]map[string]interface{}{})
	if err != nil {
		panic(err)
	}
	return &v1alpha1.Knowledge{
		ObjectMeta: v1.ObjectMeta{Name: "flavor-groups"},
		Spec: v1alpha1.KnowledgeSpec{
			SchedulingDomain: v1alpha1.SchedulingDomainNova,
			Extractor:        v1alpha1.KnowledgeExtractorSpec{Name: "flavor_groups"},
		},
		Status: v1alpha1.KnowledgeStatus{
			Conditions: []v1.Condition{{Type: v1alpha1.KnowledgeConditionReady, Status: "True"}},
			Raw:        raw,
		},
	}
}

// createTestFlavorGroupKnowledge creates a fixed-ratio (HANA-style) flavor group Knowledge CRD.
func createTestFlavorGroupKnowledge(t *testing.T) *v1alpha1.Knowledge {
	t.Helper()
	features := []map[string]interface{}{
		{
			"name": "test-group",
			"flavors": []map[string]interface{}{
				{"name": "test_c8_m32", "vcpus": 8, "memoryMB": 32752, "diskGB": 50},
			},
			"largestFlavor":  map[string]interface{}{"name": "test_c8_m32", "vcpus": 8, "memoryMB": 32752, "diskGB": 50},
			"smallestFlavor": map[string]interface{}{"name": "test_c8_m32", "vcpus": 8, "memoryMB": 32752, "diskGB": 50},
			"ramCoreRatio":   4096, // fixed RAM/core ratio → slots-based reporting
		},
	}
	raw, err := v1alpha1.BoxFeatureList(features)
	if err != nil {
		t.Fatal(err)
	}
	return &v1alpha1.Knowledge{
		ObjectMeta: v1.ObjectMeta{Name: "flavor-groups"},
		Spec: v1alpha1.KnowledgeSpec{
			SchedulingDomain: v1alpha1.SchedulingDomainNova,
			Extractor:        v1alpha1.KnowledgeExtractorSpec{Name: "flavor_groups"},
		},
		Status: v1alpha1.KnowledgeStatus{
			Conditions: []v1.Condition{{Type: v1alpha1.KnowledgeConditionReady, Status: "True"}},
			Raw:        raw,
		},
	}
}

// createVariableRatioFlavorGroupKnowledge creates a Knowledge CRD for a variable-ratio group
// (no ramCoreRatio, so RAM is reported in GiB units, not slots).
func createVariableRatioFlavorGroupKnowledge(t *testing.T, flavorMemMiB int) *v1alpha1.Knowledge {
	t.Helper()
	features := []map[string]interface{}{
		{
			"name":           "test-group",
			"flavors":        []map[string]interface{}{{"name": "test-flavor", "vcpus": 8, "memoryMB": flavorMemMiB, "diskGB": 50}},
			"largestFlavor":  map[string]interface{}{"name": "test-flavor", "vcpus": 8, "memoryMB": flavorMemMiB, "diskGB": 50},
			"smallestFlavor": map[string]interface{}{"name": "test-flavor", "vcpus": 8, "memoryMB": flavorMemMiB, "diskGB": 50},
			// no ramCoreRatio → variable-ratio group
		},
	}
	raw, err := v1alpha1.BoxFeatureList(features)
	if err != nil {
		t.Fatal(err)
	}
	return &v1alpha1.Knowledge{
		ObjectMeta: v1.ObjectMeta{Name: "flavor-groups"},
		Spec: v1alpha1.KnowledgeSpec{
			SchedulingDomain: v1alpha1.SchedulingDomainNova,
			Extractor:        v1alpha1.KnowledgeExtractorSpec{Name: "flavor_groups"},
		},
		Status: v1alpha1.KnowledgeStatus{
			Conditions: []v1.Condition{{Type: v1alpha1.KnowledgeConditionReady, Status: "True", Reason: "ExtractorSucceeded"}},
			Raw:        raw,
		},
	}
}
