// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

// Simulate a competing atomic constraint CREATE becoming visible between the
// two SHOW statements used by the losing initializer's fresh observation.
type bootstrapPublicationGraph struct {
	base                 *runnerGraph
	missing, foreign     string
	permanent, newTarget bool
	writes, observations int
}

func (g *bootstrapPublicationGraph) write(ctx context.Context, fn func(graphTx, string) error) error {
	g.writes++
	if g.writes != 1 {
		return g.base.write(ctx, fn)
	}
	indexLabel, constraintLabel := witnessLabel, witnessLabel
	if g.foreign == "index" {
		indexLabel = "Foreign"
	}
	if g.foreign == "constraint" {
		constraintLabel = "Foreign"
	}
	g.base.indexes[controlConstraint] = []*bolt.Record{indexRecord(controlConstraint, indexLabel, []string{"key"}, controlConstraint)}
	g.base.constraints[controlConstraint] = []*bolt.Record{constraintRecord(controlConstraint, constraintLabel, []string{"key"})}
	if g.foreign == "owner" {
		g.base.indexes[controlConstraint] = []*bolt.Record{indexRecord(controlConstraint, indexLabel, []string{"key"}, "foreign_owner")}
	}
	return errors.Join(ErrDatabase, errBootstrapDeadlock)
}

func (g *bootstrapPublicationGraph) read(ctx context.Context, fn func(graphTx, string) error) error {
	if g.writes == 0 {
		return g.base.read(ctx, fn)
	}
	g.observations++
	missing := ""
	if g.permanent || g.observations == 1 {
		missing = g.missing
	}
	return g.base.read(ctx, func(tx graphTx, target string) error {
		if g.newTarget {
			target = strings.Repeat("c", 64)
		}
		return fn(bootstrapPublicationTx{graphTx: tx, missing: missing}, target)
	})
}

type bootstrapPublicationTx struct {
	graphTx
	missing string
}

func (tx bootstrapPublicationTx) rows(ctx context.Context, query string, params map[string]any) ([]*bolt.Record, error) {
	if (query == indexEvidence || query == constraintEvidence) && tx.missing == "both" ||
		query == indexEvidence && tx.missing == "index" ||
		query == constraintEvidence && (tx.missing == "constraint" || tx.missing == "constraint_and_owner") {
		return nil, nil
	}
	rows, err := tx.graphTx.rows(ctx, query, params)
	if err == nil && query == indexEvidence {
		switch tx.missing {
		case "index_owner", "constraint_and_owner":
			return []*bolt.Record{indexRecord(controlConstraint, witnessLabel, []string{"key"}, nil)}, nil
		case "populating", "failed":
			row := indexRecord(controlConstraint, witnessLabel, []string{"key"}, controlConstraint)
			for i, key := range row.Keys {
				if key == "state" {
					row.Values[i] = strings.ToUpper(tx.missing)
				}
			}
			return []*bolt.Record{row}, nil
		}
	}
	return rows, err
}

func TestRunnerBootstrapReconcilesOnlyExactPartialPublication(t *testing.T) {
	for _, tc := range []struct {
		name, missing, foreign string
		permanent, newTarget   bool
		wantSuccess            bool
	}{
		{name: "complete_online", wantSuccess: true},
		{name: "no_rows_yet", missing: "both", wantSuccess: true},
		{name: "index_visible_later", missing: "index", wantSuccess: true},
		{name: "constraint_visible_later", missing: "constraint", wantSuccess: true},
		{name: "index_owner_visible_later", missing: "index_owner", wantSuccess: true},
		{name: "constraint_and_owner_visible_later", missing: "constraint_and_owner", wantSuccess: true},
		{name: "populating", missing: "populating", wantSuccess: true},
		{name: "failed", missing: "failed"},
		{name: "foreign_index", missing: "constraint", foreign: "index"},
		{name: "foreign_constraint", missing: "index", foreign: "constraint"},
		{name: "conflicting_complete_pair", foreign: "index"},
		{name: "explicit_foreign_index_owner", foreign: "owner"},
		{name: "foreign_index_only", missing: "constraint", foreign: "owner"},
		{name: "replaced_target", missing: "index", newTarget: true},
		{name: "index_never_visible", missing: "index", permanent: true},
		{name: "constraint_never_visible", missing: "constraint", permanent: true},
		{name: "index_owner_never_visible", missing: "index_owner", permanent: true},
		{name: "no_rows_ever", missing: "both", permanent: true},
		{name: "constraint_and_owner_never_visible", missing: "constraint_and_owner", permanent: true},
		{name: "never_online", missing: "populating", permanent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, base := runnerFixture(t)
				g := &bootstrapPublicationGraph{base: base, missing: tc.missing, foreign: tc.foreign, permanent: tc.permanent, newTarget: tc.newTarget}
				r.graph = g
				start := time.Now()
				err := r.Initialize(t.Context())
				elapsed := time.Since(start)
				if tc.wantSuccess {
					wantElapsed := time.Duration(0)
					if tc.missing != "" {
						wantElapsed = 50 * time.Millisecond
					}
					if err != nil || g.writes != 3 || elapsed != wantElapsed {
						t.Fatalf("exact peer publication did not converge without replay: writes=%d elapsed=%s err=%v", g.writes, elapsed, err)
					}
					if _, err := r.Plan(t.Context(), migrate.Up); err != nil {
						t.Fatal(err)
					}
					return
				}
				if !errors.Is(err, errBootstrapDeadlock) || g.writes != 1 || base.payload != "" || base.commits != 0 {
					t.Fatalf("unproven peer state advanced bootstrap: writes=%d commits=%d err=%v", g.writes, base.commits, err)
				}
				wantElapsed := time.Duration(0)
				if tc.permanent {
					wantElapsed = 5 * time.Second
				}
				if elapsed != wantElapsed {
					t.Fatalf("unexpected observation wait: %s, want %s", elapsed, wantElapsed)
				}
				if tc.newTarget && !errors.Is(err, migrate.ErrPlanChanged) {
					t.Fatal("lost target-change error identity")
				}
			})
		})
	}
}

func TestRunnerBootstrapPreflightWaitsForExactPublication(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		name := "peer_publication"
		if canceled {
			name = "caller_deadline"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, g := runnerFixture(t)
				// Initial preflight sees an exact backing index whose constraint
				// and nullable owner are not visible yet. No write has deadlocked.
				g.indexes[controlConstraint] = []*bolt.Record{indexRecord(controlConstraint, witnessLabel, []string{"key"}, nil)}
				published := make(chan struct{})
				defer func() { <-published }()
				go func() {
					defer close(published)
					time.Sleep(100 * time.Millisecond)
					g.mu.Lock()
					defer g.mu.Unlock()
					g.indexes[controlConstraint] = []*bolt.Record{indexRecord(controlConstraint, witnessLabel, []string{"key"}, controlConstraint)}
					g.constraints[controlConstraint] = []*bolt.Record{constraintRecord(controlConstraint, witnessLabel, []string{"key"})}
				}()
				ctx := t.Context()
				if canceled {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 75*time.Millisecond)
					defer cancel()
				}
				start := time.Now()
				err := r.Initialize(ctx)
				elapsed := time.Since(start)
				if canceled {
					if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrControlState) || g.commits != 0 || elapsed != 75*time.Millisecond {
						t.Fatalf("preflight ignored caller deadline or wrote: commits=%d elapsed=%s err=%v", g.commits, elapsed, err)
					}
					return
				}
				if err != nil || elapsed < 100*time.Millisecond || elapsed > 150*time.Millisecond || g.commits != 2 {
					t.Fatalf("preflight did not await exact peer publication: commits=%d elapsed=%s err=%v", g.commits, elapsed, err)
				}
				if _, err := r.Plan(t.Context(), migrate.Up); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}
