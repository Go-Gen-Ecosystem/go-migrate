// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"errors"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func TestRecoveryRequiresCommittedWitnessAndPhysicalIdentity(t *testing.T) {
	empty := objectEvidence{}
	created := objectEvidence{OID: 101, Definition: "created"}
	replacement := objectEvidence{OID: 109, Definition: "created"}
	edited := objectEvidence{OID: 101, Definition: "edited"}
	for _, tc := range []struct {
		label                 string
		dir                   migrate.Direction
		phase                 string
		before, after, actual objectEvidence
		resume, cancel        bool
	}{
		{"before create", migrate.Up, "claimed", empty, empty, empty, false, true},
		{"unwitnessed create", migrate.Up, "claimed", empty, empty, created, false, false},
		{"committed create", migrate.Up, "executed", empty, created, created, true, false},
		{"committed create then edited", migrate.Up, "executed", empty, created, edited, false, false},
		{"committed create then replaced", migrate.Up, "executed", empty, created, replacement, false, false},
		{"before drop", migrate.Down, "claimed", created, empty, created, false, true},
		{"unwitnessed drop", migrate.Down, "claimed", created, empty, empty, false, false},
		{"committed drop", migrate.Down, "executed", created, empty, empty, true, false},
		{"recreated after drop", migrate.Down, "executed", created, empty, replacement, false, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			p := &claimRecord{Token: "token", Target: "cluster1", Epoch: "epoch1", Phase: tc.phase, Version: "1",
				Table: "events", Checksum: "sum", Direction: tc.dir, Before: tc.before, After: tc.after}
			payload := journalPayload{Pending: p}
			if tc.dir == migrate.Down {
				payload.Applied = []appliedRecord{{Version: "1", Table: p.Table, Checksum: p.Checksum, Object: created}}
			}
			st := storedState{Target: p.Target, Epoch: p.Epoch, Payload: payload}
			status, err := inspect(st, tc.actual)
			if err != nil || status.CanResume != tc.resume || status.CanCancel != tc.cancel {
				t.Fatalf("inspection = %+v, %v", status, err)
			}
			for _, action := range []string{resumed, cancelled} {
				next, err := resolveClaim(payload, status, action)
				allowed := action == resumed && tc.resume || action == cancelled && tc.cancel
				if !allowed {
					if !errors.Is(err, migrate.ErrDirty) {
						t.Errorf("%s changed unproven state: %v", action, err)
					}
					continue
				}
				if err != nil || next.Pending != nil || next.Resolution != action || next.ResolvedToken != p.Token {
					t.Fatalf("%s resolution = %+v, %v", action, next, err)
				}
				switch {
				case action == cancelled:
					if len(next.Applied) != len(payload.Applied) {
						t.Fatal("cancellation changed migration history")
					}
				case tc.dir == migrate.Up:
					if len(next.Applied) != 1 || next.Applied[0].Object != created {
						t.Fatal("creation recorded without its physical witness")
					}
				default:
					if len(next.Applied) != 0 {
						t.Fatal("completed rollback remained applied")
					}
				}
			}
			st.Target = "cluster2"
			if _, err := inspect(st, tc.actual); !errors.Is(err, migrate.ErrApprovalTarget) {
				t.Fatalf("cross-target inspection = %v", err)
			}
		})
	}
}

func TestRunnerInvalidArgumentsBeforeConnection(t *testing.T) {
	if _, err := NewRunner(nil, "public", nil); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("nil pool = %v", err)
	}
	var r *Runner
	if _, err := r.Execute(t.Context(), migrate.Up, ""); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("nil runner = %v", err)
	}
	if _, err := r.InspectClaim(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("nil inspector = %v", err)
	}
	if err := r.CancelClaim(t.Context(), ""); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("nil canceller = %v", err)
	}
	if _, err := (&Runner{catalog: &Catalog{}}).Plan(t.Context(), migrate.Direction(17)); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("invalid direction = %v", err)
	}
}
