// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

// The fake retains the same explicit transaction boundary as graph: callback
// failure rolls all schema/data effects back, commit loss can preserve them.
type runnerGraph struct {
	mu                   sync.Mutex
	indexes, constraints map[string][]*bolt.Record
	payload, target      string
	commits              int
	failCommit           int
	failSchema           bool
	statements           []string
}

type runnerTransaction struct {
	*runnerGraph
	indexes, constraints map[string][]*bolt.Record
	payload              string
	statements           []string
}

func runnerFixture(t *testing.T) (*Runner, *runnerGraph) {
	t.Helper()
	catalog, err := ParseCatalog(fstest.MapFS{
		"0_people.up.cypher":   {Data: []byte("CREATE RANGE INDEX people FOR (p:Person) ON (p.last,p.first)")},
		"0_people.down.cypher": {Data: []byte("DROP INDEX people")},
		"2_unique.up.cypher":   {Data: []byte("CREATE CONSTRAINT unique_id FOR (p:Person) REQUIRE p.id IS UNIQUE")},
		"2_unique.down.cypher": {Data: []byte("DROP CONSTRAINT unique_id")},
	})
	if err != nil {
		t.Fatal(err)
	}
	g := &runnerGraph{indexes: make(map[string][]*bolt.Record), constraints: make(map[string][]*bolt.Record), target: strings.Repeat("a", 64)}
	return &Runner{graph: g, catalog: catalog, scope: strings.Repeat("b", 64)}, g
}

func copyEvidence(in map[string][]*bolt.Record) map[string][]*bolt.Record {
	out := make(map[string][]*bolt.Record, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func (g *runnerGraph) read(ctx context.Context, fn func(graphTx, string) error) error {
	return g.transact(ctx, false, fn)
}
func (g *runnerGraph) write(ctx context.Context, fn func(graphTx, string) error) error {
	return g.transact(ctx, true, fn)
}
func (g *runnerGraph) transact(ctx context.Context, write bool, fn func(graphTx, string) error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	tx := &runnerTransaction{runnerGraph: g, indexes: copyEvidence(g.indexes), constraints: copyEvidence(g.constraints), payload: g.payload}
	if err := fn(tx, g.target); err != nil {
		return err
	}
	if write {
		g.indexes, g.constraints, g.payload = tx.indexes, tx.constraints, tx.payload
		g.statements = append(g.statements, tx.statements...)
		g.commits++
		if g.commits == g.failCommit {
			return migrate.ErrCommitOutcomeUnknown
		}
	}
	return nil
}

func (tx *runnerTransaction) rows(ctx context.Context, query string, params map[string]any) ([]*bolt.Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name, _ := params["name"].(string)
	switch query {
	case indexEvidence:
		return tx.indexes[name], nil
	case constraintEvidence:
		return tx.constraints[name], nil
	case controlRead:
		if tx.payload == "" {
			return nil, nil
		}
		var header struct{ Events []json.RawMessage }
		if err := json.Unmarshal([]byte(tx.payload), &header); err != nil {
			return nil, err
		}
		return []*bolt.Record{{Keys: []string{"keyMatches", "fieldsMatch", "eventCount", "payload"}, Values: []any{true, true, int64(len(header.Events)), tx.payload}}}, nil
	case "MATCH (n:GoMigrateControl) RETURN count(n) AS count":
		count := int64(0)
		if tx.payload != "" {
			count = 1
		}
		return []*bolt.Record{{Keys: []string{"count"}, Values: []any{count}}}, nil
	default:
		if strings.HasPrefix(query, "SHOW INDEXES YIELD name, labelsOrTypes") || strings.HasPrefix(query, "SHOW CONSTRAINTS YIELD name, labelsOrTypes") {
			allowed := params["allowed"].([]string)
			evidence := tx.indexes
			if strings.HasPrefix(query, "SHOW CONSTRAINTS") {
				evidence = tx.constraints
			}
			for name, rows := range evidence {
				labels, _ := schemaStrings(rows[0], "labelsOrTypes")
				if (strings.HasPrefix(name, "gomigrate_") || slices.Contains(labels, witnessLabel)) && !slices.Contains(allowed, name) {
					return []*bolt.Record{{Keys: []string{"name"}, Values: []any{name}}}, nil
				}
			}
			return nil, nil
		}
		return nil, errors.New("unexpected production query")
	}
}

func (tx *runnerTransaction) exec(ctx context.Context, query string, params map[string]any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch query {
	case controlLock:
		return nil
	case controlSave:
		tx.payload = params["payload"].(string)
		return nil
	case controlMerge:
		if tx.payload == "" {
			tx.payload = params["payload"].(string)
		}
		return nil
	case "CREATE CONSTRAINT gomigrate_control_key IF NOT EXISTS FOR (n:GoMigrateControl) REQUIRE n.key IS UNIQUE":
		tx.indexes[controlConstraint] = []*bolt.Record{indexRecord(controlConstraint, witnessLabel, []string{"key"}, controlConstraint)}
		tx.constraints[controlConstraint] = []*bolt.Record{constraintRecord(controlConstraint, witnessLabel, []string{"key"})}
		return nil
	}
	if strings.HasPrefix(query, "CREATE RANGE INDEX `gomigrate_") {
		parts := strings.Split(query, "`")
		name := parts[1]
		if len(tx.indexes[name]) != 0 {
			return errors.New("duplicate marker")
		}
		property := parts[len(parts)-2]
		tx.indexes[name] = []*bolt.Record{indexRecord(name, witnessLabel, []string{property}, nil)}
		return nil
	}
	if strings.HasPrefix(query, "DROP INDEX `gomigrate_") {
		name := strings.Split(query, "`")[1]
		if len(tx.indexes[name]) == 0 {
			return errors.New("missing predecessor")
		}
		delete(tx.indexes, name)
		return nil
	}
	st, err := compileStatement([]byte(query))
	if err != nil {
		return err
	}
	if tx.failSchema {
		return ErrDatabase
	}
	tx.statements = append(tx.statements, query)
	switch st.Kind {
	case CreateRangeIndex:
		tx.indexes[st.Name] = []*bolt.Record{indexRecord(st.Name, st.Label, st.Properties, nil)}
	case CreateUniqueConstraint:
		tx.indexes[st.Name] = []*bolt.Record{indexRecord(st.Name, st.Label, st.Properties, st.Name)}
		tx.constraints[st.Name] = []*bolt.Record{constraintRecord(st.Name, st.Label, st.Properties)}
	case DropIndex:
		delete(tx.indexes, st.Name)
	case DropConstraint:
		delete(tx.indexes, st.Name)
		delete(tx.constraints, st.Name)
	}
	return nil
}

func TestRunnerNativeCompositionAndApprovalIsolation(t *testing.T) {
	r, g := runnerFixture(t)
	if _, err := r.Plan(t.Context(), migrate.Direction(-1)); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("invalid direction reached uninitialized database: %v", err)
	}
	if _, err := r.Execute(t.Context(), migrate.Direction(-1), strings.Repeat("a", 64)); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("invalid execution direction reached database: %v", err)
	}
	if _, err := r.Plan(t.Context(), migrate.Up); !errors.Is(err, migrate.ErrApprovalTarget) || len(g.indexes) != 0 || g.payload != "" {
		t.Fatalf("uninitialized plan: %v", err)
	}
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	initial := g.payload
	if err := r.Initialize(t.Context()); err != nil || g.payload != initial {
		t.Fatalf("idempotence: %v", err)
	}
	plan, err := r.Plan(t.Context(), migrate.Up)
	if err != nil || plan.Version != "0" {
		t.Fatalf("version zero plan: %+v %v", plan, err)
	}
	other := *r
	other.scope = strings.Repeat("c", 64)
	otherPlan, err := other.Plan(t.Context(), migrate.Up)
	if err != nil || otherPlan.ID == plan.ID {
		t.Fatalf("same physical target through new route: %v", err)
	}
	if _, err := other.Execute(t.Context(), migrate.Up, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) || g.payload != initial {
		t.Fatalf("cross-route approval: %v", err)
	}
	for _, direction := range []migrate.Direction{migrate.Up, migrate.Up, migrate.Down, migrate.Down} {
		p, err := r.Plan(t.Context(), direction)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Execute(t.Context(), direction, p.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Execute(t.Context(), direction, p.ID); !errors.Is(err, migrate.ErrPlanChanged) {
			t.Fatalf("replay: %v", err)
		}
	}
	status, err := r.Status(t.Context())
	if err != nil || status.Current != "" || status.Pending != 2 || status.Dirty || len(g.statements) != 4 {
		t.Fatalf("lifecycle status: %+v %v", status, err)
	}
	if _, err := r.Plan(t.Context(), migrate.Down); !errors.Is(err, migrate.ErrNotEnoughApplied) {
		t.Fatal(err)
	}
	g.target = strings.Repeat("d", 64)
	if _, err := r.Plan(t.Context(), migrate.Up); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("physical replacement: %v", err)
	}
}

func TestRunnerUnknownSchemaCommitRecoversWithoutReplay(t *testing.T) {
	r, g := runnerFixture(t)
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	g.failCommit = g.commits + 2 // Durable claim succeeds; schema commit reply is lost.
	if _, err := r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatalf("commit loss: %v", err)
	}
	claim, err := r.InspectClaim(t.Context())
	if err != nil || claim == nil || !claim.Ready || !claim.Witness || claim.PredecessorExists {
		t.Fatalf("claim: %+v %v", claim, err)
	}
	claim.Statement.Properties[0] = "mutated"
	if _, err := r.Plan(t.Context(), migrate.Up); !errors.Is(err, migrate.ErrDirty) {
		t.Fatalf("dirty gate: %v", err)
	}
	recovered := *r
	recovered.scope = strings.Repeat("e", 64)
	if err := recovered.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := recovered.Resume(t.Context()); err != nil || len(g.statements) != 1 {
		t.Fatalf("recovery replayed DDL: %v", err)
	}
	status, err := r.Status(t.Context())
	if err != nil || status.Current != "0" || status.Dirty {
		t.Fatalf("recovered status: %+v %v", status, err)
	}
}

func TestRunnerAbortedSchemaClaimCannotBeReleased(t *testing.T) {
	r, g := runnerFixture(t)
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	g.failSchema = true
	if _, err := r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, migrate.ErrDirty) {
		t.Fatalf("schema failure: %v", err)
	}
	before := g.payload
	if err := r.Resume(t.Context()); !errors.Is(err, migrate.ErrDirty) || before != g.payload || len(g.statements) != 0 {
		t.Fatalf("unproved claim released: %v", err)
	}
	if err := r.Initialize(t.Context()); err != nil || before != g.payload {
		t.Fatalf("reinitialize changed dirty claim: %v", err)
	}
}

func TestControlJournalRejectsAmbiguousHistory(t *testing.T) {
	r, g := runnerFixture(t)
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(t.Context(), migrate.Up, p.ID); err != nil {
		t.Fatal(err)
	}
	var original controlState
	if err := json.Unmarshal([]byte(g.payload), &original); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*controlState){
		func(s *controlState) { s.Identity = s.Witness },
		func(s *controlState) {
			s.Events[0].Checksum = strings.Repeat("0", 64)
			s.Events[1].Checksum = s.Events[0].Checksum
		},
		func(s *controlState) { s.Events[0].Version = "00"; s.Events[1].Version = "00" },
		func(s *controlState) { s.Events[1].Token = s.Events[1].Predecessor },
		func(s *controlState) {
			e := s.Events[0]
			e.Token = nextWitness
			e.Predecessor = s.Witness
			s.Events = append(s.Events, e)
		},
	} {
		var state controlState
		encoded, _ := json.Marshal(original)
		_ = json.Unmarshal(encoded, &state)
		mutate(&state)
		encoded, _ = json.Marshal(state)
		if _, err := decodeControl(string(encoded)); !errors.Is(err, ErrControlState) {
			t.Fatalf("corrupt journal accepted: %v", err)
		}
	}
	if _, err := decodeControl(strings.Replace(g.payload, "\"Format\":1", "\"Format\":1,\"Format\":1", 1)); !errors.Is(err, ErrControlState) {
		t.Fatalf("duplicate JSON accepted: %v", err)
	}
}

func TestControlJournalRejectsTinyEventsBeforeRetainedAllocation(t *testing.T) {
	// A corrupt bounded string must not grow an event slice before the first
	// structurally impossible element is rejected.
	var events controlEvents
	data := []byte("[" + strings.Repeat("{},", 1024) + "{}]")
	if err := json.Unmarshal(data, &events); !errors.Is(err, ErrControlState) || len(events) != 0 {
		t.Fatalf("tiny corrupt events retained: count=%d error=%v", len(events), err)
	}
}

func TestRunnerRecoveryRequiresIntactPermanentGenesis(t *testing.T) {
	for _, state := range []string{"missing", "FAILED", "foreign"} {
		t.Run(state, func(t *testing.T) {
			r, g := runnerFixture(t)
			if err := r.Initialize(t.Context()); err != nil {
				t.Fatal(err)
			}
			p, err := r.Plan(t.Context(), migrate.Up)
			if err != nil {
				t.Fatal(err)
			}
			g.failCommit = g.commits + 2
			if _, err := r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, migrate.ErrDirty) {
				t.Fatal(err)
			}
			var journal controlState
			if err := json.Unmarshal([]byte(g.payload), &journal); err != nil {
				t.Fatal(err)
			}
			name := genesisName(journal.Identity)
			switch state {
			case "missing":
				delete(g.indexes, name)
			case "FAILED":
				setEvidence(g.indexes[name][0], "state", "FAILED")
			case "foreign":
				setEvidence(g.indexes[name][0], "properties", []any{"foreign"})
			}
			before := g.payload
			if claim, err := r.InspectClaim(t.Context()); err == nil || claim != nil {
				t.Fatalf("invalid genesis certified: %+v %v", claim, err)
			}
			if err := r.Resume(t.Context()); err == nil || before != g.payload {
				t.Fatalf("invalid genesis finalized: %v", err)
			}
		})
	}
}

type delayedBootstrap struct {
	base          *runnerGraph
	stale         controlState
	writes, reads int
}

func (g *delayedBootstrap) read(ctx context.Context, fn func(graphTx, string) error) error {
	g.reads++
	return g.base.read(ctx, func(tx graphTx, target string) error {
		if g.reads == 2 {
			return fn(&staleBootstrapTx{graphTx: tx, stale: g.stale}, target)
		}
		return fn(tx, target)
	})
}

func (g *delayedBootstrap) write(ctx context.Context, fn func(graphTx, string) error) error {
	g.writes++
	return g.base.write(ctx, func(tx graphTx, target string) error {
		if g.writes == 2 {
			return fn(&staleBootstrapTx{graphTx: tx, stale: g.stale}, target)
		}
		return fn(tx, target)
	})
}

type staleBootstrapTx struct {
	graphTx
	stale controlState
}

func (tx *staleBootstrapTx) rows(ctx context.Context, query string, params map[string]any) ([]*bolt.Record, error) {
	if query == controlRead {
		payload, _ := json.Marshal(tx.stale)
		return []*bolt.Record{{Keys: []string{"keyMatches", "fieldsMatch", "eventCount", "payload"}, Values: []any{true, true, int64(0), string(payload)}}}, nil
	}
	if query == indexEvidence && params["name"] == genesisName(tx.stale.Identity) {
		return nil, nil
	}
	if strings.HasPrefix(query, "SHOW INDEXES YIELD name, labelsOrTypes") || strings.HasPrefix(query, "SHOW CONSTRAINTS YIELD name, labelsOrTypes") {
		return nil, nil
	}
	return tx.graphTx.rows(ctx, query, params)
}

func TestRunnerDelayedBootstrapCannotResurrectConsumedWitness(t *testing.T) {
	r, g := runnerFixture(t)
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	var initial controlState
	if err := json.Unmarshal([]byte(g.payload), &initial); err != nil {
		t.Fatal(err)
	}
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(t.Context(), migrate.Up, p.ID); err != nil {
		t.Fatal(err)
	}
	before := g.payload
	// The schema phase observes the old genesis read, as a delayed initializer
	// can under read committed. STRICT permanent CREATE must still collide.
	r.graph = &delayedBootstrap{base: g, stale: initial}
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	if g.payload != before || len(g.indexes[witnessPrefix+initial.Witness]) != 0 || len(g.statements) != 1 {
		t.Fatal("delayed bootstrap recreated a consumed predecessor")
	}
}

type bootstrapConflictGraph struct {
	base           *runnerGraph
	stage, writes  int
	conflict       error
	cancel         context.CancelFunc
	beforeConflict func()
}

func (g *bootstrapConflictGraph) read(ctx context.Context, fn func(graphTx, string) error) error {
	return g.base.read(ctx, fn)
}

func (g *bootstrapConflictGraph) write(ctx context.Context, fn func(graphTx, string) error) error {
	g.writes++
	if g.writes == g.stage {
		if g.beforeConflict != nil {
			g.beforeConflict()
		}
		if g.cancel != nil {
			g.cancel()
		}
		return g.conflict
	}
	return g.base.write(ctx, fn)
}

func TestRunnerConcurrentBootstrapStageConflictVerifiesOnlyPostcondition(t *testing.T) {
	for stage := 1; stage <= 3; stage++ {
		t.Run(string(rune('0'+stage)), func(t *testing.T) {
			r, g := runnerFixture(t)
			// A peer has committed the required state before this initializer's
			// conflicting schema/MERGE response. No write is replayed.
			writes := 3
			f := &bootstrapConflictGraph{base: g, stage: 1, conflict: ErrDatabase}
			if stage == 1 {
				f.beforeConflict = func() {
					g.indexes[controlConstraint] = []*bolt.Record{indexRecord(controlConstraint, witnessLabel, []string{"key"}, controlConstraint)}
					g.constraints[controlConstraint] = []*bolt.Record{constraintRecord(controlConstraint, witnessLabel, []string{"key"})}
				}
			} else {
				if err := r.Initialize(t.Context()); err != nil {
					t.Fatal(err)
				}
				f.stage = stage - 1
				writes = 2 // An observed exact constraint skips redundant CREATE.
			}
			r.graph = f
			if err := r.Initialize(t.Context()); err != nil {
				t.Fatalf("committed peer's stage%d not observed: %v", stage, err)
			}
			if f.writes != writes || len(g.statements) != 0 {
				t.Fatal("bootstrap replayed a stage or changed committed peer state")
			}
		})
	}
}

func TestRunnerBootstrapDeadlockWaitsOnlyForCompatibleAbsentStage(t *testing.T) {
	for _, state := range []string{"peer", "missing", "foreign"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, g := runnerFixture(t)
				f := &bootstrapConflictGraph{base: g, stage: 1, conflict: errors.Join(ErrDatabase, errBootstrapDeadlock)}
				f.beforeConflict = func() {
					if state == "foreign" {
						g.indexes[controlConstraint] = []*bolt.Record{indexRecord(controlConstraint, "Foreign", []string{"key"}, nil)}
					}
					if state == "peer" {
						go func() {
							time.Sleep(100 * time.Millisecond)
							g.mu.Lock()
							defer g.mu.Unlock()
							g.indexes[controlConstraint] = []*bolt.Record{indexRecord(controlConstraint, witnessLabel, []string{"key"}, controlConstraint)}
							g.constraints[controlConstraint] = []*bolt.Record{constraintRecord(controlConstraint, witnessLabel, []string{"key"})}
						}()
					}
				}
				r.graph = f
				start := time.Now()
				err := r.Initialize(t.Context())
				elapsed := time.Since(start)
				switch state {
				case "peer":
					if err != nil || f.writes != 3 || elapsed < 100*time.Millisecond {
						t.Fatalf("peer outcome not awaited: writes=%d elapsed=%s err=%v", f.writes, elapsed, err)
					}
				case "missing":
					if !errors.Is(err, errBootstrapDeadlock) || elapsed != 5*time.Second || f.writes != 1 {
						t.Fatalf("missing outcome unbounded or replayed: %s %v", elapsed, err)
					}
				case "foreign":
					if !errors.Is(err, errBootstrapDeadlock) || elapsed != 0 || f.writes != 1 {
						t.Fatalf("foreign metadata polled/adopted: %s %v", elapsed, err)
					}
				}
			})
		})
	}
}

func TestRunnerBootstrapLostCommitAcknowledgmentConvergesByStage(t *testing.T) {
	for stage := 1; stage <= 3; stage++ {
		t.Run(string(rune('0'+stage)), func(t *testing.T) {
			r, g := runnerFixture(t)
			g.failCommit = stage
			if err := r.Initialize(t.Context()); err != nil {
				t.Fatalf("durable stage%d not verified: %v", stage, err)
			}
			if _, err := r.Plan(t.Context(), migrate.Up); err != nil {
				t.Fatal(err)
			}
			if g.commits != 3 || len(g.statements) != 0 {
				t.Fatal("bootstrap replayed an acknowledged-unknown write")
			}
		})
	}
}

func TestRunnerBootstrapConflictCannotAdoptMissingForeignOrCanceledState(t *testing.T) {
	for _, state := range []string{"missing", "foreign", "canceled"} {
		t.Run(state, func(t *testing.T) {
			r, g := runnerFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := &bootstrapConflictGraph{base: g, stage: 1, conflict: ErrDatabase}
			if state == "foreign" {
				g.indexes[controlConstraint] = []*bolt.Record{indexRecord(controlConstraint, "Foreign", []string{"key"}, nil)}
			}
			if state == "canceled" {
				f.cancel = cancel
			}
			r.graph = f
			err := r.Initialize(ctx)
			if state == "foreign" {
				if err == nil || f.writes != 0 || g.payload != "" {
					t.Fatalf("foreign state reached a bootstrap write: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrDatabase) || f.writes != 1 || g.payload != "" {
				t.Fatalf("invalid state adopted: %v", err)
			}
			if state == "canceled" && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation identity lost: %v", err)
			}
		})
	}
}

type rotatingBootstrapTarget struct {
	*runnerGraph
	reads int
}

func (g *rotatingBootstrapTarget) read(ctx context.Context, fn func(graphTx, string) error) error {
	err := g.runnerGraph.read(ctx, fn)
	g.reads++
	if g.reads == 1 {
		g.target = strings.Repeat("f", 64)
	}
	return err
}

func TestRunnerBootstrapPinsPhysicalDatabaseBeforeSchemaWrite(t *testing.T) {
	r, g := runnerFixture(t)
	r.graph = &rotatingBootstrapTarget{runnerGraph: g}
	if err := r.Initialize(t.Context()); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("switched physical database accepted: %v", err)
	}
	if len(g.indexes) != 0 || len(g.constraints) != 0 || g.payload != "" || g.commits != 0 {
		t.Fatal("bootstrap wrote after physical database changed")
	}
}
