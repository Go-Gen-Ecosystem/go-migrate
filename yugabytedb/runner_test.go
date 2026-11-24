// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package yugabytedb

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
)

type runnerFixture struct {
	mu               sync.Mutex
	state            storedState
	targetID         string
	tables           map[string]tableEvidence
	oid              uint32
	dispatches       []string
	saves            int
	loseSave         int
	loseDispatch     bool
	refuseDispatch   bool
	objectErr        error
	mutateAfterClaim bool
}

func newRunnerFixture(t *testing.T) (*Runner, *runnerFixture) {
	t.Helper()
	cat, err := ParseCatalog(fstest.MapFS{"1_events.up.sql": {Data: []byte("CREATE TABLE events (id INTEGER PRIMARY KEY, title TEXT)")}, "1_events.down.sql": {Data: []byte("DROP TABLE events")}})
	if err != nil {
		t.Fatal(err)
	}
	f := &runnerFixture{targetID: strings.Repeat("a", 64), oid: 100, tables: map[string]tableEvidence{}}
	return &Runner{backend: f, catalog: cat, schema: "app"}, f
}
func (f *runnerFixture) locked(ctx context.Context, action func(lockedBackend) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return action(f)
}
func (f *runnerFixture) target(context.Context) (targetEvidence, error) {
	return targetEvidence{Identity: f.targetID, Schema: "app"}, nil
}
func cloneFixtureState(s storedState) (storedState, error) {
	raw, err := encodeJournal(s.Payload)
	if err != nil {
		return storedState{}, err
	}
	s.Payload, err = decodeJournal(raw)
	return s, err
}
func (f *runnerFixture) load(context.Context) (storedState, error) {
	if f.state.Target != f.targetID {
		return storedState{}, migrate.ErrApprovalTarget
	}
	if err := validateJournalScope(f.state, "app"); err != nil {
		return storedState{}, err
	}
	return cloneFixtureState(f.state)
}
func (f *runnerFixture) initialize(ctx context.Context) (storedState, error) {
	if f.state.Epoch != "" {
		return f.load(ctx)
	}
	f.state = storedState{Target: f.targetID, Epoch: strings.Repeat("b", 32), ControlOID: 77, Payload: journalPayload{Format: 1, Applied: journalRows{}}}
	return f.load(ctx)
}
func (f *runnerFixture) save(_ context.Context, before storedState, next journalPayload) (storedState, error) {
	if before.Revision != f.state.Revision || before.Epoch != f.state.Epoch || before.Target != f.state.Target || before.ControlOID != f.state.ControlOID {
		return storedState{}, migrate.ErrPlanChanged
	}
	after := before
	after.Revision++
	after.Payload = next
	if err := validateJournalScope(after, "app"); err != nil {
		return storedState{}, err
	}
	var err error
	f.state, err = cloneFixtureState(after)
	if err != nil {
		return storedState{}, err
	}
	f.saves++
	if f.mutateAfterClaim && next.Pending != nil {
		f.tables[next.Pending.Migration.Table] = tableEvidence{Exists: true, OID: 500, RelFileNode: 500, Fingerprint: strings.Repeat("e", 64)}
	}
	if f.saves == f.loseSave {
		return storedState{}, migrate.ErrCommitOutcomeUnknown
	}
	return cloneFixtureState(f.state)
}
func (f *runnerFixture) object(_ context.Context, name string) (tableEvidence, error) {
	if f.objectErr != nil {
		return tableEvidence{}, f.objectErr
	}
	return f.tables[name], nil
}
func fixtureObject(row appliedRecord, oid uint32) tableEvidence {
	return tableEvidence{Exists: true, OID: oid, RelFileNode: oid, Fingerprint: fieldhash.Sum("fixture-table", row.Table, row.Checksum, row.Marker), Marker: row.Marker, name: row.Table, primary: row.PrimaryKey, columns: slices.Clone([]Column(row.Columns))}
}
func (f *runnerFixture) dispatch(_ context.Context, sql string) error {
	f.dispatches = append(f.dispatches, sql)
	c := f.state.Payload.Pending
	if c == nil || sql != c.SQL {
		return ErrDatabase
	}
	if f.refuseDispatch {
		return ErrDatabase
	}
	if c.Direction == migrate.Up {
		f.oid++
		f.tables[c.Migration.Table] = fixtureObject(c.Migration, f.oid)
	} else {
		delete(f.tables, c.Migration.Table)
	}
	if f.loseDispatch {
		return ErrDatabase
	}
	return nil
}
func initializeFixture(t *testing.T, r *Runner) {
	t.Helper()
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
}
func executeFixture(t *testing.T, r *Runner, dir migrate.Direction) Plan {
	t.Helper()
	p, err := r.Plan(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	applied, err := r.Execute(t.Context(), dir, p.ID)
	if err != nil || applied.ID != p.ID {
		t.Fatalf("Execute=%+v %v", applied, err)
	}
	return p
}

func TestRunnerReviewedLifecycleAndABABinding(t *testing.T) {
	r, f := newRunnerFixture(t)
	initializeFixture(t, r)
	first := executeFixture(t, r, migrate.Up)
	if len(f.dispatches) != 1 || f.dispatches[0] != first.SQL || !strings.Contains(first.SQL, first.Marker) || !strings.Contains(first.SQL, `pg_catalog."int4"`) {
		t.Fatalf("unreviewed dispatch: %+v %+v", first, f.dispatches)
	}
	status, err := r.Status(t.Context())
	if err != nil || status.Dirty || status.Current != "1" || status.Pending != 0 || len(status.Migrations) != 1 || status.Migrations[0].State != migrate.StateApplied {
		t.Fatalf("Status=%+v %v", status, err)
	}
	if err := r.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	noop, err := r.Plan(t.Context(), migrate.Up)
	if err != nil || noop.Version != "" {
		t.Fatalf("no-op=%+v %v", noop, err)
	}
	if _, err := r.Execute(t.Context(), migrate.Up, noop.ID); err != nil || len(f.dispatches) != 1 {
		t.Fatalf("no-op replayed SQL: %v", err)
	}
	down := executeFixture(t, r, migrate.Down)
	if down.SQL != `DROP TABLE "app"."events"` || !strings.Contains(down.Source, "1_events.down.sql") {
		t.Fatalf("Down=%+v", down)
	}
	if _, err := r.Execute(t.Context(), migrate.Down, down.ID); !errors.Is(err, migrate.ErrPlanChanged) || len(f.dispatches) != 2 {
		t.Fatalf("stale Down=%v", err)
	}
	again, err := r.Plan(t.Context(), migrate.Up)
	if err != nil || again.ID == first.ID || again.Marker == first.Marker {
		t.Fatalf("ABA plan reused: %+v %v", again, err)
	}
	if _, err := r.Execute(t.Context(), migrate.Up, first.ID); !errors.Is(err, migrate.ErrPlanChanged) || len(f.dispatches) != 2 {
		t.Fatalf("stale Up dispatched: %v", err)
	}
	executeFixture(t, r, migrate.Up)
	if f.state.Payload.Applied[0].Object.OID == 101 {
		t.Fatal("new installation adopted old physical identity")
	}
}

func TestRunnerUnknownDispatchRecoversWithoutReplay(t *testing.T) {
	for _, dir := range []migrate.Direction{migrate.Up, migrate.Down} {
		t.Run(dir.String(), func(t *testing.T) {
			r, f := newRunnerFixture(t)
			initializeFixture(t, r)
			if dir == migrate.Down {
				executeFixture(t, r, migrate.Up)
			}
			p, err := r.Plan(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			f.loseDispatch = true
			if _, err := r.Execute(t.Context(), dir, p.ID); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
				t.Fatalf("lost dispatch=%v", err)
			}
			sourceFree := &Runner{backend: f, schema: "app"}
			claim, err := sourceFree.InspectClaim(t.Context())
			if err != nil || claim == nil || !claim.CanResume || claim.PlanID != p.ID || claim.SQL != p.SQL {
				t.Fatalf("claim=%+v %v", claim, err)
			}
			calls := len(f.dispatches)
			if err := sourceFree.Resume(t.Context(), claim.Token); err != nil {
				t.Fatal(err)
			}
			if err := sourceFree.Resume(t.Context(), claim.Token); err != nil || len(f.dispatches) != calls {
				t.Fatalf("idempotent resume replayed: %v", err)
			}
			if f.state.Payload.Pending != nil {
				t.Fatal("claim remained pending")
			}
		})
	}
}

func TestRunnerClaimCASAndFinalCASLoss(t *testing.T) {
	for _, save := range []int{1, 2} {
		t.Run(string(rune('0'+save)), func(t *testing.T) {
			r, f := newRunnerFixture(t)
			initializeFixture(t, r)
			p, err := r.Plan(t.Context(), migrate.Up)
			if err != nil {
				t.Fatal(err)
			}
			f.loseSave = save
			if _, err := r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || !errors.Is(err, migrate.ErrDirty) {
				t.Fatalf("CAS reply loss=%v", err)
			}
			if save == 1 {
				if len(f.dispatches) != 0 || f.state.Payload.Pending == nil {
					t.Fatal("claim ack loss submitted DDL")
				}
				claim, err := r.InspectClaim(t.Context())
				if err != nil || claim == nil || claim.CanResume {
					t.Fatalf("missing CREATE proved complete: %+v %v", claim, err)
				}
				if err := r.Resume(t.Context(), claim.Token); !errors.Is(err, migrate.ErrDirty) || len(f.dispatches) != 0 {
					t.Fatalf("missing CREATE resumed: %v", err)
				}
			} else {
				if f.state.Payload.Pending != nil || len(f.dispatches) != 1 {
					t.Fatal("terminal update did not occur")
				}
				if err := r.Resume(t.Context(), f.state.Payload.LastToken); err != nil || len(f.dispatches) != 1 {
					t.Fatalf("final receipt=%v", err)
				}
			}
		})
	}
}

func TestRunnerRejectsDriftPendingAndCopiedControl(t *testing.T) {
	for _, kind := range []string{"oid", "shape", "marker", "target", "epoch", "source"} {
		t.Run(kind, func(t *testing.T) {
			r, f := newRunnerFixture(t)
			initializeFixture(t, r)
			executeFixture(t, r, migrate.Up)
			p, err := r.Plan(t.Context(), migrate.Down)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "oid":
				e := f.tables["events"]
				e.OID++
				f.tables["events"] = e
			case "shape":
				e := f.tables["events"]
				e.Fingerprint = strings.Repeat("f", 64)
				f.tables["events"] = e
			case "marker":
				e := f.tables["events"]
				e.Marker = "gm_own_" + strings.Repeat("d", 40)
				f.tables["events"] = e
			case "target":
				f.targetID = strings.Repeat("c", 64)
			case "epoch":
				f.state.Epoch = strings.Repeat("c", 32)
			case "source":
				r.catalog.entries[0].metadata.Checksum = strings.Repeat("d", 64)
			}
			if _, err := r.Execute(t.Context(), migrate.Down, p.ID); err == nil || len(f.dispatches) != 1 {
				t.Fatalf("drift accepted: %v", err)
			}
		})
	}
	r, f := newRunnerFixture(t)
	initializeFixture(t, r)
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	f.mutateAfterClaim = true
	if _, err := r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, migrate.ErrDirty) || len(f.dispatches) != 0 {
		t.Fatalf("pre-dispatch drift=%v", err)
	}
	status, err := r.Status(t.Context())
	if err != nil || !status.Dirty || status.Migrations[0].State != migrate.StateFailed {
		t.Fatalf("dirty status=%+v %v", status, err)
	}
	if _, err := r.Plan(t.Context(), migrate.Up); !errors.Is(err, migrate.ErrDirty) {
		t.Fatal(err)
	}
	f.objectErr = ErrEvidence
	claim, err := r.InspectClaim(t.Context())
	if !errors.Is(err, migrate.ErrDirty) || claim == nil || claim.Observed || claim.CanResume {
		t.Fatalf("unknown evidence claimed success: %+v %v", claim, err)
	}
}

func TestRunnerApprovalConcurrencyAndRecoveryTokenIsolation(t *testing.T) {
	r, f := newRunnerFixture(t)
	initializeFixture(t, r)
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := make(chan error, 2)
	for range 2 {
		go func() { _, err := r.Execute(t.Context(), migrate.Up, p.ID); outcomes <- err }()
	}
	a, b := <-outcomes, <-outcomes
	if (a == nil) == (b == nil) || len(f.dispatches) != 1 {
		t.Fatalf("approval race=%v %v %d", a, b, len(f.dispatches))
	}
	old := f.state.Payload.LastToken
	next, err := r.Plan(t.Context(), migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	f.refuseDispatch = true
	if _, err := r.Execute(t.Context(), migrate.Down, next.ID); !errors.Is(err, migrate.ErrDirty) {
		t.Fatal(err)
	}
	if err := r.Resume(t.Context(), old); !errors.Is(err, migrate.ErrPlanChanged) || f.state.Payload.Pending == nil {
		t.Fatalf("old token consumed newer claim: %v", err)
	}
}

func TestJournalCanonicalBoundsAndRecordValidation(t *testing.T) {
	r, f := newRunnerFixture(t)
	initializeFixture(t, r)
	executeFixture(t, r, migrate.Up)
	raw, err := encodeJournal(f.state.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeJournal(raw); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{[]byte(`{"format":1,"format":1,"applied":[]}`), []byte(`{"format":1,"applied":[],"unknown":true}`), append(slices.Clone(raw), []byte(" {}")...), []byte(`{"format":1,"applied":[` + strings.Repeat("{},", maxApplied) + `{}]}`), []byte(`{"format":1,"applied":[],"pending":{"migration":{"columns":[` + strings.Repeat("{},", 256) + `{}]}}}`)} {
		if _, err := decodeJournal(bad); !errors.Is(err, ErrControlState) {
			t.Fatalf("corrupt image accepted: %v", err)
		}
	}
	for _, mutate := range []func(*storedState){
		func(s *storedState) { s.Payload.Applied = append(s.Payload.Applied, s.Payload.Applied[0]) },
		func(s *storedState) { s.Payload.Applied[0].Columns[0].Type = "BIGINT" },
		func(s *storedState) { s.ControlOID++ }, func(s *storedState) { s.Revision = 0 },
	} {
		copy, err := cloneFixtureState(f.state)
		if err != nil {
			t.Fatal(err)
		}
		mutate(&copy)
		if err := validateStoredState(copy); !errors.Is(err, ErrControlState) {
			t.Fatalf("corrupt state accepted: %v", err)
		}
	}
	f.state.Revision = math.MaxInt64
	if _, err := r.Plan(t.Context(), migrate.Down); err != nil {
		t.Fatal(err)
	}
	p, err := r.Plan(t.Context(), migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(t.Context(), migrate.Down, p.ID); !errors.Is(err, ErrControlState) || len(f.dispatches) != 1 {
		t.Fatalf("exhausted revision dispatched: %v", err)
	}
}

func TestRunnerCapacityPreflightBeforeJournalOrDDL(t *testing.T) {
	r, f := newRunnerFixture(t)
	initializeFixture(t, r)
	executeFixture(t, r, migrate.Up)
	template := f.state.Payload.Applied[0]
	const count = 500
	f.state.Revision = count * 2
	f.state.Payload.Applied = make(journalRows, count)
	r.catalog.entries = make([]catalogEntry, count+1)
	for i := range count {
		row := template
		row.Version = strconv.Itoa(i + 1)
		row.Table = "events_" + strconv.Itoa(i)
		row.Source = strings.Repeat("s", 16000)
		row.Revision = int64(i) * 2
		row.Checksum = checksumStatement(recordStatement(row))
		row.Marker = markerFor(f.state, row.Revision, row.Version, row.Checksum)
		row.Object = identityOf(fixtureObject(row, uint32(i+1000)))
		f.state.Payload.Applied[i] = row
	}
	raw, err := json.Marshal(f.state.Payload)
	if err != nil {
		t.Fatal(err)
	}
	remaining := maxJournalBytes - 256 - len(raw)
	if remaining < 0 {
		t.Fatal("fixture starts beyond journal quota")
	}
	for i := range f.state.Payload.Applied {
		row := &f.state.Payload.Applied[i]
		sourceExtra := min(16384-len(row.Source), remaining)
		row.Source += strings.Repeat("s", sourceExtra)
		remaining -= sourceExtra
		descriptionExtra := min(4096-len(row.Description), remaining)
		row.Description += strings.Repeat("d", descriptionExtra)
		remaining -= descriptionExtra
		r.catalog.entries[i] = catalogEntry{metadata: migrate.Migration{Version: row.Version, Description: row.Description, Source: row.Source, Checksum: row.Checksum, NoTx: true}, up: recordStatement(*row)}
	}
	if remaining != 0 {
		t.Fatal("fixture could not reach byte quota")
	}
	next := template
	next.Table = "next_table"
	next.Version = "501"
	next.Source = "501_next.up.sql"
	next.Checksum = checksumStatement(recordStatement(next))
	r.catalog.entries[count] = catalogEntry{metadata: migrate.Migration{Version: next.Version, Description: next.Description, Source: next.Source, Checksum: next.Checksum, NoTx: true}, up: recordStatement(next)}
	if _, err := encodeJournal(f.state.Payload); err != nil {
		t.Fatalf("valid near-quota history rejected: %v", err)
	}
	plan, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	saves, dispatches := f.saves, len(f.dispatches)
	if _, err := r.Execute(t.Context(), migrate.Up, plan.ID); !errors.Is(err, ErrControlState) || f.saves != saves || len(f.dispatches) != dispatches || f.state.Payload.Pending != nil {
		t.Fatalf("quota rejection came after mutation: %v", err)
	}
}

func TestCapacityProjectionDoesNotRequireFabricatedOIDUniqueness(t *testing.T) {
	r, f := newRunnerFixture(t)
	initializeFixture(t, r)
	executeFixture(t, r, migrate.Up)
	f.state.Payload.Applied[0].Object.OID = math.MaxUint32
	row := f.state.Payload.Applied[0]
	row.Version = "2"
	row.Table = "other"
	row.Revision = f.state.Revision
	row.Object = tableIdentity{}
	row.Checksum = checksumStatement(recordStatement(row))
	row.Marker = markerFor(f.state, row.Revision, row.Version, row.Checksum)
	c := claimRecord{Token: strings.Repeat("c", 32), Target: f.state.Target, Epoch: f.state.Epoch, ControlOID: f.state.ControlOID, Revision: f.state.Revision, Schema: "app", Direction: migrate.Up, Migration: row, Description: row.Description, Source: row.Source}
	var err error
	c.SQL, err = claimSQL(c)
	if err != nil {
		t.Fatal(err)
	}
	c.PlanID = planFingerprint(f.state, c.Revision, c.Direction, row, c.SQL, c.Before)
	p := f.state.Payload
	p.Pending = &c
	if err := reserveCapacity(p); err != nil {
		t.Fatalf("size-only representative collided with installed OID: %v", err)
	}
}
