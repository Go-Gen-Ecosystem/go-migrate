// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

func applyFixtureVersions(t *testing.T, r *Runner, count int) {
	t.Helper()
	for range count {
		plan, err := r.Plan(t.Context(), migrate.Up)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Execute(t.Context(), migrate.Up, plan.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func failedFixtureClaim(t *testing.T, r *Runner, g *runnerGraph, direction migrate.Direction) (Plan, *ClaimStatus) {
	t.Helper()
	plan, err := r.Plan(t.Context(), direction)
	if err != nil {
		t.Fatal(err)
	}
	g.failSchema = true
	_, err = r.Execute(t.Context(), direction, plan.ID)
	g.failSchema = false
	if !errors.Is(err, migrate.ErrDirty) {
		t.Fatalf("expected unproved claim: %v", err)
	}
	claim, err := r.InspectClaim(t.Context())
	if err != nil || claim == nil || !claim.PredecessorExists || claim.Ready || claim.CancellationReady {
		t.Fatalf("unproved claim=%+v error=%v", claim, err)
	}
	return plan, claim
}

func TestCancelClaimNativeProfileAndApprovalInvalidation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		applied   int
		direction migrate.Direction
	}{
		{"create range", 0, migrate.Up}, {"drop range", 1, migrate.Down},
		{"create uniqueness", 1, migrate.Up}, {"drop uniqueness", 2, migrate.Down},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, g := runnerFixture(t)
			if err := r.Initialize(t.Context()); err != nil {
				t.Fatal(err)
			}
			applyFixtureVersions(t, r, tc.applied)
			before, err := r.Status(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			plan, claim := failedFixtureClaim(t, r, g, tc.direction)
			payload := g.payload
			statements := len(g.statements)
			if err := r.CancelClaim(t.Context(), "invalid"); !errors.Is(err, migrate.ErrInvalidArgument) {
				t.Fatal(err)
			}
			wrong := strings.Repeat("0", 32)
			if wrong == claim.Token {
				wrong = strings.Repeat("1", 32)
			}
			if err := r.CancelClaim(t.Context(), wrong); !errors.Is(err, migrate.ErrPlanChanged) || g.payload != payload {
				t.Fatalf("wrong token changed active claim: %v", err)
			}
			if err := r.CancelClaim(t.Context(), claim.Token); err != nil {
				t.Fatal(err)
			}
			after, err := r.Status(t.Context())
			if err != nil || after.Dirty || after.Current != before.Current || after.Pending != before.Pending {
				t.Fatalf("cancellation changed applied history: before=%+v after=%+v err=%v", before, after, err)
			}
			if len(g.statements) != statements {
				t.Fatal("cancellation dispatched application Cypher")
			}
			var state controlState
			if err := json.Unmarshal([]byte(g.payload), &state); err != nil {
				t.Fatal(err)
			}
			if state.Events[len(state.Events)-1].Kind != "cancel" || state.Witness != claim.CancellationToken || len(state.Witness) != 33 {
				t.Fatal("cancellation termination/witness not bound to original claim")
			}
			commits := g.commits
			if err := r.CancelClaim(t.Context(), claim.Token); err != nil || g.commits != commits {
				t.Fatalf("repeat cancel mutated state: %v", err)
			}
			if _, err := r.Execute(t.Context(), tc.direction, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) {
				t.Fatalf("old approval survived cancellation: %v", err)
			}
			next, err := r.Plan(t.Context(), tc.direction)
			if err != nil || next.ID == plan.ID || next.Version != plan.Version {
				t.Fatalf("new approval: %+v %v", next, err)
			}
			if _, err := r.Execute(t.Context(), tc.direction, next.ID); err != nil {
				t.Fatalf("normal dispatch cannot consume canceled predecessor: %v", err)
			}
			if len(g.indexes[witnessPrefix+claim.CancellationToken]) != 0 {
				t.Fatal("cancellation predecessor was reused instead of consumed")
			}
		})
	}
}

func TestCancelClaimLostCommitAndHistoryReplyRecoverWithoutReplay(t *testing.T) {
	for _, offset := range []int{1, 2} {
		t.Run(string(rune('0'+offset)), func(t *testing.T) {
			r, g := runnerFixture(t)
			if err := r.Initialize(t.Context()); err != nil {
				t.Fatal(err)
			}
			_, claim := failedFixtureClaim(t, r, g, migrate.Up)
			g.failCommit = g.commits + offset
			err := r.CancelClaim(t.Context(), claim.Token)
			if !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
				t.Fatalf("lost cancellation reply: %v", err)
			}
			if offset == 1 {
				evidence, err := r.InspectClaim(t.Context())
				if err != nil || evidence == nil || !evidence.CancellationReady || !evidence.CancellationWitness || evidence.Ready || evidence.Witness || evidence.PredecessorExists {
					t.Fatalf("cancel evidence=%+v error=%v", evidence, err)
				}
			}
			// Recovery needs the recorded typed command and physical target,
			// not the authoring source or the old route's approval scope.
			empty, err := ParseCatalog(fstest.MapFS{})
			if err != nil {
				t.Fatal(err)
			}
			recovery := &Runner{graph: g, catalog: empty, scope: strings.Repeat("f", 64)}
			if err := recovery.Resume(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := recovery.CancelClaim(t.Context(), claim.Token); err != nil {
				t.Fatal(err)
			}
			status, err := r.Status(t.Context())
			if err != nil || status.Dirty || status.Current != "" || len(g.statements) != 0 {
				t.Fatalf("recovered cancellation=%+v error=%v", status, err)
			}
		})
	}
}

func TestCancelClaimRefusesOriginalSuccessAndApplicationDrift(t *testing.T) {
	for _, mode := range []string{"original committed", "foreign schema", "failed schema"} {
		t.Run(mode, func(t *testing.T) {
			r, g := runnerFixture(t)
			if err := r.Initialize(t.Context()); err != nil {
				t.Fatal(err)
			}
			var claim *ClaimStatus
			if mode == "original committed" {
				plan, err := r.Plan(t.Context(), migrate.Up)
				if err != nil {
					t.Fatal(err)
				}
				g.failCommit = g.commits + 2
				if _, err := r.Execute(t.Context(), migrate.Up, plan.ID); !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
					t.Fatal(err)
				}
				claim, err = r.InspectClaim(t.Context())
				if err != nil {
					t.Fatal(err)
				}
			} else {
				_, claim = failedFixtureClaim(t, r, g, migrate.Up)
				g.indexes[claim.Statement.Name] = []*bolt.Record{indexRecord(claim.Statement.Name, claim.Statement.Label, claim.Statement.Properties, nil)}
				if mode == "failed schema" {
					setEvidence(g.indexes[claim.Statement.Name][0], "state", "FAILED")
				}
			}
			before := g.payload
			if err := r.CancelClaim(t.Context(), claim.Token); !errors.Is(err, migrate.ErrDirty) || g.payload != before {
				t.Fatalf("unproved cancellation accepted: %v", err)
			}
			if len(g.indexes[witnessPrefix+claim.CancellationToken]) != 0 {
				t.Fatal("invalid cancellation witness committed")
			}
			if mode == "original committed" {
				if err := r.Resume(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := r.CancelClaim(t.Context(), claim.Token); !errors.Is(err, migrate.ErrPlanChanged) {
					t.Fatalf("successful history canceled: %v", err)
				}
			}
		})
	}
}

func TestCancelClaimOldTokenCannotSelectLaterActiveClaim(t *testing.T) {
	r, g := runnerFixture(t)
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, first := failedFixtureClaim(t, r, g, migrate.Up)
	if err := r.CancelClaim(t.Context(), first.Token); err != nil {
		t.Fatal(err)
	}
	_, second := failedFixtureClaim(t, r, g, migrate.Up)
	payload, commits := g.payload, g.commits
	if err := r.CancelClaim(t.Context(), first.Token); err != nil || g.payload != payload || g.commits != commits {
		t.Fatalf("old canceled token selected later claim: %v", err)
	}
	active, err := r.InspectClaim(t.Context())
	if err != nil || active == nil || active.Token != second.Token || !active.PredecessorExists {
		t.Fatalf("later claim changed: %+v %v", active, err)
	}
	if err := r.CancelClaim(t.Context(), second.Token); err != nil {
		t.Fatalf("second cancellation cannot consume first cancellation marker: %v", err)
	}
}

func TestCancellationReservationMatchesExactCanonicalBytes(t *testing.T) {
	r, g := runnerFixture(t)
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, claim := failedFixtureClaim(t, r, g, migrate.Up)
	var state controlState
	if err := json.Unmarshal([]byte(g.payload), &state); err != nil {
		t.Fatal(err)
	}
	complete := *state.pending()
	complete.Kind = "complete"
	state.Events = append(state.Events, complete)
	state.Witness = complete.Token
	completion, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	state.Events[len(state.Events)-1].Kind = "cancel"
	state.Witness = claim.CancellationToken
	canceled, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	calculated := cancellationBytes(len(completion), complete.Token, claim.CancellationToken)
	if calculated != len(canceled) {
		t.Fatalf("reservation=%d actual=%d", calculated, len(canceled))
	}
	// Translate the same exact delta to either side of the configured cap
	// without allocating another maximum-sized journal in the default suite.
	for _, completionSize := range []int{maxJournalBytes - 1, maxJournalBytes, maxJournalBytes + 1} {
		if got := cancellationBytes(completionSize, complete.Token, claim.CancellationToken); got-completionSize != len(canceled)-len(completion) {
			t.Fatal("boundary reservation changed byte delta")
		}
	}
	reused := state.Events[0]
	reused.Predecessor = state.Witness
	if _, err := addClaim(state, reused); !errors.Is(err, ErrControlState) {
		t.Fatalf("consumed claim token reused: %v", err)
	}
}
