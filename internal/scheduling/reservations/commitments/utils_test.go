// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"testing"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func makeReservations(names ...string) []v1alpha1.Reservation {
	res := make([]v1alpha1.Reservation, len(names))
	for i, n := range names {
		res[i] = v1alpha1.Reservation{ObjectMeta: metav1.ObjectMeta{Name: n}}
	}
	return res
}

func TestGetMaxSlotIndex(t *testing.T) {
	tests := []struct {
		name  string
		input []string
		want  int
	}{
		{
			name:  "finds highest index",
			input: []string{"commitment-abc123-0", "commitment-abc123-5", "commitment-abc123-2"},
			want:  5,
		},
		{
			name:  "empty list",
			input: []string{},
			want:  -1,
		},
		{
			name:  "invalid names — no valid index",
			input: []string{"invalid-name", "commitment-abc123"}, // second: missing slot index
			want:  -1,
		},
		{
			name:  "generateName-style suffix — non-integer last segment skipped",
			input: []string{"commitment-abc123-xk7mq"},
			want:  -1,
		},
		{
			name: "mixed list — generateName suffix skipped, parsable max returned",
			// "commitment-abc-xk7mq" is skipped; parsable indices are 0 and 2 → max is 2
			input: []string{"commitment-abc-2", "commitment-abc-xk7mq", "commitment-abc-0"},
			want:  2,
		},
		{
			// UUID last segment "446655440000" is a valid integer per strconv.Atoi.
			// GetMaxSlotIndex is documented to skip only non-integer last segments, so it
			// returns the parsed integer. This test makes that behaviour explicit.
			name:  "UUID ending in digit segment — last segment parsed as large integer",
			input: []string{"commitment-550e8400-e29b-41d4-a716-446655440000"},
			want:  446655440000,
		},
		{
			name:  "single valid element",
			input: []string{"commitment-abc-7"},
			want:  7,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := GetMaxSlotIndex(makeReservations(tc.input...))
			if got != tc.want {
				t.Errorf("GetMaxSlotIndex(%v) = %d, want %d", tc.input, got, tc.want)
			}
		})
	}
}

func TestGetNextSlotIndex(t *testing.T) {
	tests := []struct {
		name  string
		input []string
		want  int
	}{
		{
			name:  "increments by one",
			input: []string{"commitment-abc123-0", "commitment-abc123-3"},
			want:  4,
		},
		{
			name:  "empty list returns 0",
			input: []string{},
			want:  0,
		},
		{
			// generateName suffixes are skipped; parsable max is 2 → next is 3
			name:  "mixed list — generateName suffix skipped, increments from parsable max",
			input: []string{"commitment-abc-0", "commitment-abc-xk7mq", "commitment-abc-2"},
			want:  3,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := GetNextSlotIndex(makeReservations(tc.input...))
			if got != tc.want {
				t.Errorf("GetNextSlotIndex(%v) = %d, want %d", tc.input, got, tc.want)
			}
		})
	}
}

func TestExtractCommitmentUUID_SimpleUUID(t *testing.T) {
	uuid := extractCommitmentUUID("commitment-abc123-0")
	if uuid != "abc123" {
		t.Errorf("expected abc123, got %s", uuid)
	}
}

func TestExtractCommitmentUUID_ComplexUUID(t *testing.T) {
	// UUID with dashes (like standard UUID format)
	uuid := extractCommitmentUUID("commitment-550e8400-e29b-41d4-a716-446655440000-5")
	if uuid != "550e8400-e29b-41d4-a716-446655440000" {
		t.Errorf("expected full UUID, got %s", uuid)
	}
}

func TestExtractCommitmentUUID_NoSlotIndex(t *testing.T) {
	uuid := extractCommitmentUUID("commitment-abc123")
	if uuid != "abc123" {
		t.Errorf("expected abc123, got %s", uuid)
	}
}
