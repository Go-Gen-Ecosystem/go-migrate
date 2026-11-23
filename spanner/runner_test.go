// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/cloudspannerecosystem/memefish"
	"github.com/cloudspannerecosystem/memefish/ast"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"google.golang.org/api/option"
	api "google.golang.org/api/spanner/v1"
)

func runnerCatalog(t *testing.T, mode OwnershipMode, second bool) *Catalog {
	t.Helper()
	files := fstest.MapFS{"1_events.up.sql": {Data: []byte("CREATE TABLE Events (Id INT64, Value STRING(MAX)) PRIMARY KEY (Id)")}, "1_events.down.sql": {Data: []byte("DROP TABLE Events")}}
	if second {
		files["2_next.up.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE NextTable (Id INT64 NOT NULL) PRIMARY KEY (Id)")}
		files["2_next.down.sql"] = &fstest.MapFile{Data: []byte("DROP TABLE NextTable")}
	}
	c, err := ParseCatalogWithMode(files, mode)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type appWire struct {
	base                 *backendWire
	operations           map[string][]string
	applied              map[string]bool
	polls                map[string]int
	appSubmits, appReads int
}

func (w *appWire) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPatch {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var request api.UpdateDatabaseDdlRequest
		if json.Unmarshal(raw, &request) != nil {
			return nil, ErrBackend
		}
		if len(request.Statements) == 1 && request.Statements[0] != controlDDL {
			w.appSubmits++
			name := backendTestDatabase + "/operations/" + request.OperationId
			w.operations[name] = slices.Clone(request.Statements)
			w.polls[name] = 2
			return w.base.reply(r, 200, map[string]any{"name": name, "done": false})
		}
	}
	if statements, ok := w.operations[strings.TrimPrefix(r.URL.Path, "/v1/")]; ok && r.Method == http.MethodGet {
		w.appReads++
		name := strings.TrimPrefix(r.URL.Path, "/v1/")
		metadata := map[string]any{"@type": ddlMetadataType, "database": backendTestDatabase, "statements": statements}
		if w.polls[name] > 0 {
			w.polls[name]--
			return w.base.reply(r, 200, map[string]any{"name": name, "metadata": metadata})
		}
		if !w.applied[name] {
			sql := statements[0]
			if strings.HasPrefix(sql, "CREATE TABLE") {
				w.base.ddl = append(w.base.ddl, sql)
			} else {
				drop, err := compileStatement(sql)
				if err != nil {
					return nil, ErrBackend
				}
				kept := []string{}
				for _, ddl := range w.base.ddl {
					_, exists, err := findTableDDL([]string{ddl}, drop.Table)
					if err != nil {
						return nil, err
					}
					if !exists {
						kept = append(kept, ddl)
					}
				}
				w.base.ddl = kept
			}
			w.applied[name] = true
		}
		metadata["commitTimestamps"] = []string{"2026-11-23T10:00:01Z"}
		return w.base.reply(r, 200, map[string]any{"name": name, "metadata": metadata, "done": true, "response": map[string]any{"@type": "type.googleapis.com/google.protobuf.Empty"}})
	}
	return w.base.RoundTrip(r)
}

func TestRunnerPublicRESTCompositionWaitsForManagedPending(t *testing.T) {
	base, _, _ := backendFixture(t)
	wire := &appWire{base: base, operations: map[string][]string{}, applied: map[string]bool{}, polls: map[string]int{}}
	service, err := api.NewService(t.Context(), option.WithHTTPClient(&http.Client{Transport: wire}), option.WithEndpoint("http://127.0.0.1:12345/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(service, backendTestDatabase, runnerCatalog(t, Marked, false))
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	up, err := runner.Plan(t.Context(), migrate.Up)
	if err != nil || up.Warning == "" || !strings.Contains(up.SQL, "gm_own_") || !up.Reversible {
		t.Fatal(up, err)
	}
	reviewed := up
	up.SQL = "changed"
	fresh, err := runner.Plan(t.Context(), migrate.Up)
	if err != nil || fresh.ID != reviewed.ID || fresh.SQL != reviewed.SQL {
		t.Fatal("plan retained caller mutation", err)
	}
	got, err := runner.Execute(t.Context(), migrate.Up, reviewed.ID)
	if err != nil || got.ID != reviewed.ID || wire.appSubmits != 1 || wire.appReads < 4 {
		t.Fatal("managed pending did not reach positive completion", got, err, wire.appSubmits, wire.appReads)
	}
	noop, err := runner.Plan(t.Context(), migrate.Up)
	if err != nil || noop.Version != "" || noop.Warning != "" {
		t.Fatal("no-op claims schema change", noop, err)
	}
	status, err := runner.Status(t.Context())
	if err != nil || status.Dirty || status.Current != "1" || status.Pending != 0 {
		t.Fatal(status, err)
	}
	if err := runner.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	down, err := runner.Plan(t.Context(), migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Execute(t.Context(), migrate.Down, down.ID); err != nil || wire.appSubmits != 2 {
		t.Fatal(err)
	}
	if _, err := runner.Execute(t.Context(), migrate.Up, reviewed.ID); !errors.Is(err, migrate.ErrPlanChanged) || wire.appSubmits != 2 {
		t.Fatal("ABA plan reused", err)
	}
}

type memoryOperation struct {
	sql     string
	pending int
	applied bool
}
type memoryCoordinator struct {
	mu                                         sync.Mutex
	snap                                       serviceSnapshot
	state                                      *storedState
	operations                                 map[string]*memoryOperation
	submissions, cas                           int
	pendingPolls                               int
	loseBefore, loseAfter, loseClaim, conflict bool
	afterReserve                               func()
}

func memoryBackend() *memoryCoordinator {
	return &memoryCoordinator{snap: serviceSnapshot{Database: backendTestDatabase, Endpoint: "http://127.0.0.1:12345/", Incarnation: "2026-11-23T10:00:00Z"}, operations: map[string]*memoryOperation{}}
}
func copyStored(s storedState) storedState { s.Payload = slices.Clone(s.Payload); return s }
func (b *memoryCoordinator) Snapshot(context.Context) (serviceSnapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.snap
	s.DDL = slices.Clone(s.DDL)
	return s, nil
}
func (b *memoryCoordinator) Load(context.Context) (storedState, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == nil {
		return storedState{}, ErrControlState
	}
	return copyStored(*b.state), nil
}
func (b *memoryCoordinator) Initialize(_ context.Context, raw []byte) (storedState, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == nil {
		s := storedState{Epoch: backendTestEpoch, Payload: slices.Clone(raw)}
		b.state = &s
		b.snap.DDL = append(b.snap.DDL, controlDDL)
	}
	return copyStored(*b.state), nil
}
func (b *memoryCoordinator) CompareAndSwap(_ context.Context, before storedState, raw []byte) (storedState, error) {
	b.mu.Lock()
	if b.conflict || b.state == nil || before.Epoch != b.state.Epoch || before.Generation != b.state.Generation || !bytes.Equal(before.Payload, b.state.Payload) {
		b.mu.Unlock()
		return storedState{}, migrate.ErrPlanChanged
	}
	b.cas++
	b.state.Generation++
	b.state.Payload = slices.Clone(raw)
	out := copyStored(*b.state)
	hook := b.afterReserve
	b.afterReserve = nil
	lost := b.loseClaim
	b.loseClaim = false
	b.mu.Unlock()
	if hook != nil {
		hook()
	}
	if lost {
		return storedState{}, migrate.ErrCommitOutcomeUnknown
	}
	return out, nil
}
func (b *memoryCoordinator) Submit(_ context.Context, id string, sql []string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.submissions++
	if b.loseBefore {
		return ErrBackend
	}
	op := &memoryOperation{sql: sql[0], pending: b.pendingPolls}
	b.operations[id] = op
	if b.loseAfter {
		if err := b.apply(op); err != nil {
			return err
		}
		return ErrBackend
	}
	return nil
}
func (b *memoryCoordinator) Inspect(_ context.Context, id string, statements []string) (DDLReport, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	op := b.operations[id]
	if op == nil || len(statements) != 1 || op.sql != statements[0] {
		return DDLReport{State: Unknown}, ErrOperationUnverified
	}
	if op.pending > 0 {
		op.pending--
		return DDLReport{State: Pending}, nil
	}
	if err := b.apply(op); err != nil {
		return DDLReport{State: Unknown}, err
	}
	return DDLReport{State: Complete, CommitTimes: []time.Time{time.Unix(1, 0).UTC()}}, nil
}
func (b *memoryCoordinator) apply(op *memoryOperation) error {
	if op.applied {
		return nil
	}
	ddl, err := memefish.ParseDDL("", op.sql)
	if err != nil {
		return ErrBackend
	}
	switch s := ddl.(type) {
	case *ast.CreateTable:
		b.snap.DDL = append(b.snap.DDL, op.sql)
	case *ast.DropTable:
		kept := []string{}
		for _, definition := range b.snap.DDL {
			_, exists, err := findTableDDL([]string{definition}, s.Name.Idents[0].Name)
			if err != nil {
				return err
			}
			if !exists {
				kept = append(kept, definition)
			}
		}
		b.snap.DDL = kept
	default:
		return ErrBackend
	}
	op.applied = true
	return nil
}
func initializedRunner(t *testing.T, b *memoryCoordinator, c *Catalog) *Runner {
	t.Helper()
	r, err := newRunner(b, backendTestDatabase, c)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	return r
}
func applyNext(t *testing.T, r *Runner) Plan {
	t.Helper()
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(t.Context(), migrate.Up, p.ID); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunnerMixedOwnershipKeepsPreservedBoundary(t *testing.T) {
	b := memoryBackend()
	first := initializedRunner(t, b, runnerCatalog(t, PreserveDDL, false))
	preserved := applyNext(t, first)
	if preserved.Reversible || strings.Contains(preserved.SQL, "gm_own_") {
		t.Fatal(preserved)
	}
	marked, err := newRunner(b, backendTestDatabase, runnerCatalog(t, Marked, true))
	if err != nil {
		t.Fatal(err)
	}
	applyNext(t, marked)
	status, err := marked.Status(t.Context())
	if err != nil || status.Migrations[0].Reversible || !status.Migrations[1].Reversible {
		t.Fatal(status, err)
	}
	down, err := marked.Plan(t.Context(), migrate.Down)
	if err != nil || down.Mode != Marked {
		t.Fatal(down, err)
	}
	if _, err := marked.Execute(t.Context(), migrate.Down, down.ID); err != nil {
		t.Fatal(err)
	}
	before := b.submissions
	if _, err := marked.Plan(t.Context(), migrate.Down); !errors.Is(err, migrate.ErrIrreversible) || b.submissions != before {
		t.Fatal("preserved installation became reversible", err)
	}
}

func TestRunnerLostSubmissionRecoversWithoutResubmitting(t *testing.T) {
	for _, after := range []bool{false, true} {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			b := memoryBackend()
			r := initializedRunner(t, b, runnerCatalog(t, Marked, false))
			plan, err := r.Plan(t.Context(), migrate.Up)
			if err != nil {
				t.Fatal(err)
			}
			b.loseAfter, b.loseBefore = after, !after
			if _, err := r.Execute(t.Context(), migrate.Up, plan.ID); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
				t.Fatal(err)
			}
			if _, err := r.Plan(t.Context(), migrate.Up); !errors.Is(err, migrate.ErrDirty) {
				t.Fatal("claim stopped blocking", err)
			}
			operator, err := newRunner(b, backendTestDatabase, nil)
			if err != nil {
				t.Fatal(err)
			}
			claim, err := operator.InspectClaim(t.Context())
			if claim == nil || claim.PlanID != plan.ID || claim.SQL != plan.SQL || claim.OperationID != operationFor(plan.ID) {
				t.Fatal(claim, err)
			}
			if after {
				if err != nil || claim.State != Complete {
					t.Fatal(claim, err)
				}
				if err := operator.Resume(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				if !errors.Is(err, migrate.ErrDirty) || claim.State != Unknown {
					t.Fatal(claim, err)
				}
				if err := operator.Resume(t.Context()); !errors.Is(err, migrate.ErrDirty) {
					t.Fatal(err)
				}
			}
			if b.submissions != 1 {
				t.Fatal("recovery resubmitted DDL")
			}
		})
	}
}

func TestRunnerConcurrentApprovalAndPredispatchDrift(t *testing.T) {
	b := memoryBackend()
	r := initializedRunner(t, b, runnerCatalog(t, Marked, false))
	plan, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	b.pendingPolls = 1
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Go(func() { <-start; _, err := r.Execute(t.Context(), migrate.Up, plan.ID); results <- err })
	}
	close(start)
	workers.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		} else if !errors.Is(err, migrate.ErrPlanChanged) && !errors.Is(err, migrate.ErrDirty) {
			t.Fatal(err)
		}
	}
	if success != 1 || b.submissions != 1 {
		t.Fatal("concurrent writers escaped CAS", success, b.submissions)
	}
	b = memoryBackend()
	r = initializedRunner(t, b, runnerCatalog(t, Marked, false))
	plan, err = r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	b.afterReserve = func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.snap.DDL = append(b.snap.DDL, "CREATE TABLE Events (Id INT64) PRIMARY KEY (Id)")
	}
	if _, err := r.Execute(t.Context(), migrate.Up, plan.ID); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, ErrTableEvidence) || b.submissions != 0 {
		t.Fatal("changed schema dispatched", err)
	}
}

func TestRunnerGeneratedMarkerCollisionsNeverClaim(t *testing.T) {
	for _, constraint := range []bool{false, true} {
		b := memoryBackend()
		r := initializedRunner(t, b, runnerCatalog(t, Marked, false))
		p, err := r.Plan(t.Context(), migrate.Up)
		if err != nil {
			t.Fatal(err)
		}
		marker := markerFor(p.Target, backendTestEpoch, p.Revision, p.Version, p.Checksum)
		sql := "CREATE INDEX `" + marker + "` ON OtherTable (Id)"
		if constraint {
			sql = "CREATE TABLE OtherTable (Id INT64, CONSTRAINT `" + marker + "` CHECK (Id IS NULL OR Id IS NOT NULL)) PRIMARY KEY (Id)"
		}
		b.snap.DDL = append(b.snap.DDL, sql)
		if _, err := r.Plan(t.Context(), migrate.Up); !errors.Is(err, ErrTableEvidence) || b.cas != 0 || b.submissions != 0 {
			t.Fatal("marker collision reserved work", err)
		}
	}
}

func TestRunnerPendingCancellationRetainsClaimAndHonorsDeadline(t *testing.T) {
	b := memoryBackend()
	r := initializedRunner(t, b, runnerCatalog(t, Marked, false))
	plan, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	b.pendingPolls = 100000
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := r.Execute(ctx, migrate.Up, plan.ID); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, context.DeadlineExceeded) || b.submissions != 1 {
		t.Fatal("pending cancellation lost durable state", err)
	}
	status, err := r.Status(t.Context())
	if err != nil || !status.Dirty || status.Migrations[0].State != migrate.StateFailed {
		t.Fatal(status, err)
	}
	b.mu.Lock()
	b.operations[operationFor(plan.ID)].pending = 0
	b.mu.Unlock()
	operator, err := newRunner(b, backendTestDatabase, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := operator.Resume(t.Context()); err != nil || b.submissions != 1 {
		t.Fatal(err)
	}
	long, stop := context.WithTimeout(t.Context(), 2*time.Minute)
	defer stop()
	bound, done, err := boundedContext(long)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	want, _ := long.Deadline()
	got, _ := bound.Deadline()
	if !want.Equal(got) {
		t.Fatal("explicit longer deadline shortened")
	}
}

func TestRunnerRejectsTargetEpochSourceAndCorruptImages(t *testing.T) {
	b := memoryBackend()
	r := initializedRunner(t, b, runnerCatalog(t, Marked, false))
	approved, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	b.snap.Endpoint = "http://127.0.0.1:22345/"
	if _, err := r.Execute(t.Context(), migrate.Up, approved.ID); !errors.Is(err, migrate.ErrApprovalTarget) || b.submissions != 0 {
		t.Fatal(err)
	}
	b.snap.Endpoint = "http://127.0.0.1:12345/"
	b.state.Epoch = strings.Repeat("a", 32)
	if _, err := r.Execute(t.Context(), migrate.Up, approved.ID); !errors.Is(err, migrate.ErrPlanChanged) || b.submissions != 0 {
		t.Fatal(err)
	}
	b.state.Epoch = backendTestEpoch
	preserved, err := newRunner(b, backendTestDatabase, runnerCatalog(t, PreserveDDL, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := preserved.Execute(t.Context(), migrate.Up, approved.ID); !errors.Is(err, migrate.ErrPlanChanged) || b.submissions != 0 {
		t.Fatal(err)
	}
	valid := slices.Clone(b.state.Payload)
	for _, raw := range [][]byte{[]byte(`{"format":1,"format":1}`), append(slices.Clone(valid), []byte(` {}`)...), bytes.Replace(valid, []byte(`"applied":[]`), []byte(`"applied":null`), 1), bytes.Replace(valid, []byte(`"format":1`), []byte(`"format":1,"unknown":true`), 1)} {
		b.state.Payload = raw
		if _, err := r.Plan(t.Context(), migrate.Up); !errors.Is(err, ErrControlState) {
			t.Fatal("corrupt image admitted", err)
		}
	}
	b.state.Payload = valid
	applyNext(t, r)
	edited, err := ParseCatalog(fstest.MapFS{"1_events.up.sql": {Data: []byte("CREATE TABLE Events (Id INT64 NOT NULL, Value STRING(MAX)) PRIMARY KEY (Id)")}})
	if err != nil {
		t.Fatal(err)
	}
	changed, err := newRunner(b, backendTestDatabase, edited)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := changed.Plan(t.Context(), migrate.Up); !errors.Is(err, migrate.ErrChecksumMismatch) {
		t.Fatal(err)
	}
}

func TestRunnerPreflightsFiniteJournalQuotaBeforeClaim(t *testing.T) {
	b := memoryBackend()
	files := fstest.MapFS{}
	for i := range 33 {
		sql := fmt.Sprintf("/*%s*/ CREATE TABLE Large%d (Id INT64) PRIMARY KEY (Id)", strings.Repeat("x", 62500), i)
		files[fmt.Sprintf("%d_large.up.sql", i+1)] = &fstest.MapFile{Data: []byte(sql)}
	}
	catalog, err := ParseCatalogWithMode(files, PreserveDDL)
	if err != nil {
		t.Fatal(err)
	}
	r := initializedRunner(t, b, catalog)
	target, err := targetIdentity(b.snap, backendTestDatabase)
	if err != nil {
		t.Fatal(err)
	}
	payload := journalPayload{Format: 1, Target: target, Incarnation: b.snap.Incarnation, Applied: []installation{}}
	for i := range 32 {
		entry := catalog.entries[i]
		sql, err := createSQL(entry.up, PreserveDDL, "")
		if err != nil {
			t.Fatal(err)
		}
		payload.Applied = append(payload.Applied, installation{Version: entry.metadata.Version, Checksum: entry.metadata.Checksum, Table: entry.up.Table, CreateSQL: sql, Mode: PreserveDDL, Warning: PreserveDDL.warning(), Revision: int64(2 * i), PlanID: checksumSQL(fmt.Sprintf("prior%d", i))})
		b.snap.DDL = append(b.snap.DDL, sql)
	}
	raw, err := encodePayload(payload)
	if err != nil {
		t.Fatal("fixture should fit before next claim", err)
	}
	b.state.Payload = raw
	b.state.Generation = 64
	if _, err := r.Plan(t.Context(), migrate.Up); !errors.Is(err, ErrControlState) || b.cas != 0 || b.submissions != 0 {
		t.Fatal("unrecordable step reached CAS/DDL", err)
	}
}
