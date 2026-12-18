// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package commitments

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/cobaltcore-dev/cortex/api/v1alpha1"
)

func candidateMap(cs ...PAYGCandidate) map[string]PAYGCandidate {
	m := make(map[string]PAYGCandidate, len(cs))
	for _, c := range cs {
		m[c.VMID] = c
	}
	return m
}

func TestSlotAnnotator_AnnotateSlot(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name           string
		slot           *v1alpha1.Reservation
		cands          map[string]PAYGCandidate
		targetMB       uint64
		ascending      bool
		wantPatched    bool
		wantAnnotation string
		wantRemaining  map[string]uint64
	}{
		{
			name:           "fresh patch annotates and debits candidate",
			slot:           crHostSlot("empty", 8192, 0, ""),
			cands:          candidateMap(PAYGCandidate{VMID: "vm-a", HVName: testHost, MemoryMB: 8192}),
			targetMB:       8192,
			ascending:      false,
			wantPatched:    true,
			wantAnnotation: "vm-a",
			wantRemaining:  map[string]uint64{"vm-a": 0},
		},
		{
			name:           "slot already holds chosen candidate — debits and returns patched=true",
			slot:           withAnnotation(crHostSlot("empty", 8192, 0, ""), "vm-a"),
			cands:          candidateMap(PAYGCandidate{VMID: "vm-a", HVName: testHost, MemoryMB: 8192}),
			targetMB:       8192,
			ascending:      false,
			wantPatched:    true,
			wantAnnotation: "vm-a",
			wantRemaining:  map[string]uint64{"vm-a": 0},
		},
		{
			name:           "empty candidate map writes nothing",
			slot:           crHostSlot("empty", 8192, 0, ""),
			cands:          map[string]PAYGCandidate{},
			targetMB:       8192,
			ascending:      false,
			wantPatched:    false,
			wantAnnotation: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := buildPaygClient(t, tt.slot)
			a := slotAnnotator{k8sClient: c, logger: logr.Discard()}

			_, patched := a.annotateSlot(ctx, tt.slot, tt.cands, tt.targetMB, tt.ascending)

			if patched != tt.wantPatched {
				t.Errorf("patched = %v, want %v", patched, tt.wantPatched)
			}
			if got := annotationFromClient(t, c, tt.slot.Name); got != tt.wantAnnotation {
				t.Errorf("slot annotation = %q, want %q", got, tt.wantAnnotation)
			}
			for vmID, want := range tt.wantRemaining {
				if got := tt.cands[vmID].RemainingMemoryMB(); got != want {
					t.Errorf("remaining for %q = %d, want %d", vmID, got, want)
				}
			}
		})
	}

	// Standalone: needs a client whose Patch always fails.
	t.Run("patch error is swallowed, nothing debited", func(t *testing.T) {
		slot := crHostSlot("empty", 8192, 0, "")
		base := fake.NewClientBuilder().WithScheme(paygScheme(t)).WithObjects(slot).Build()
		errClient := interceptor.NewClient(base, interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return errors.New("patch boom")
			},
		})
		a := slotAnnotator{k8sClient: errClient, logger: logr.Discard()}
		cands := candidateMap(PAYGCandidate{VMID: "vm-a", HVName: testHost, MemoryMB: 8192})

		committedMB, patched := a.annotateSlot(ctx, slot, cands, 8192, false)

		if patched || committedMB != 0 {
			t.Fatalf("got (committedMB=%d, patched=%v), want (0, false) on patch error", committedMB, patched)
		}
		if rem := cands["vm-a"].RemainingMemoryMB(); rem != 8192 {
			t.Errorf("remaining = %d, want 8192 (no debit on patch error)", rem)
		}
	})
}
