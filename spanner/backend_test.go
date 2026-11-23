// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"google.golang.org/api/option"
	api "google.golang.org/api/spanner/v1"
)

const backendTestDatabase = "projects/fixture-project/instances/fixture-instance/databases/fixture_db"
const backendTestEpoch = "0123456789abcdef0123456789abcdef"

type backendWire struct {
	t                                                                                   *testing.T
	ddl                                                                                 []string
	state                                                                               *storedState
	pending                                                                             *storedState
	operations                                                                          map[string][]string
	pendingPolls                                                                        int
	operationReads, submissions, inserts, updates, commits, rollbacks, deletions, reads int
	commitLoss, emptyCommit, failWrite                                                  bool
	incarnation                                                                         string
	createdByPeer                                                                       bool
	requests                                                                            int
	onOperationRead                                                                     func()
	abortBegin                                                                          bool
}

func (w *backendWire) reply(r *http.Request, status int, value any) (*http.Response, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		w.t.Fatal(err)
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw)), Request: r}, nil
}

func (w *backendWire) RoundTrip(r *http.Request) (*http.Response, error) {
	w.requests++
	base := "/v1/" + backendTestDatabase
	if r.Header.Get("Authorization") != "" || (r.URL.Path != base && !strings.HasPrefix(r.URL.Path, base+"/")) {
		w.t.Fatal("backend escaped its exact resource or used authentication")
	}
	if r.Method == http.MethodGet && r.URL.Path == base {
		return w.reply(r, 200, map[string]any{"name": backendTestDatabase, "state": "READY", "databaseDialect": "GOOGLE_STANDARD_SQL", "createTime": w.incarnation})
	}
	if r.Method == http.MethodGet && r.URL.Path == base+"/ddl" {
		return w.reply(r, 200, map[string]any{"statements": w.ddl})
	}
	if r.Method == http.MethodPatch && r.URL.Path == base+"/ddl" {
		w.submissions++
		var request api.UpdateDatabaseDdlRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil || len(request.Statements) != 1 || request.Statements[0] != controlDDL {
			w.t.Fatal("bootstrap did not submit strict exact control CREATE")
		}
		if w.createdByPeer {
			w.ddl = []string{controlDDL}
			w.state = &storedState{Epoch: backendTestEpoch, Generation: 0, Payload: []byte(`{"peer":true}`)}
			return w.reply(r, 409, map[string]any{"error": map[string]any{"code": 409, "message": "private server diagnostic"}})
		}
		w.ddl = []string{controlDDL}
		w.operations[request.OperationId] = request.Statements
		return w.reply(r, 200, map[string]any{"name": backendTestDatabase + "/operations/" + request.OperationId})
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, base+"/operations/") {
		w.operationReads++
		if w.onOperationRead != nil {
			w.onOperationRead()
		}
		id := strings.TrimPrefix(r.URL.Path, base+"/operations/")
		statements, ok := w.operations[id]
		if !ok {
			return w.reply(r, 404, map[string]any{"error": map[string]any{"code": 404, "message": "private diagnostic"}})
		}
		metadata := map[string]any{"@type": ddlMetadataType, "database": backendTestDatabase, "statements": statements}
		if w.pendingPolls > 0 {
			w.pendingPolls--
			return w.reply(r, 200, map[string]any{"name": backendTestDatabase + "/operations/" + id, "metadata": metadata})
		}
		metadata["commitTimestamps"] = []string{"2026-11-23T10:00:00Z"}
		return w.reply(r, 200, map[string]any{"name": backendTestDatabase + "/operations/" + id, "metadata": metadata, "done": true, "response": map[string]any{"@type": "type.googleapis.com/google.protobuf.Empty"}})
	}
	if r.Method == http.MethodPost && r.URL.Path == base+"/sessions" {
		return w.reply(r, 200, map[string]any{"name": backendTestDatabase + "/sessions/own"})
	}
	if r.Method == http.MethodDelete && r.URL.Path == base+"/sessions/own" {
		w.deletions++
		return w.reply(r, 200, map[string]any{})
	}
	if r.Method == http.MethodPost && r.URL.Path == base+"/sessions/own:beginTransaction" {
		if w.abortBegin {
			return w.reply(r, http.StatusConflict, map[string]any{"error": map[string]any{"code": 409, "message": "private aborted diagnostic"}})
		}
		var request api.BeginTransactionRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.Options == nil || request.Options.ReadWrite == nil {
			w.t.Fatal("CAS not read-write transaction")
		}
		return w.reply(r, 200, map[string]any{"id": "dHhu"})
	}
	if r.Method == http.MethodPost && r.URL.Path == base+"/sessions/own:executeSql" {
		var request api.ExecuteSqlRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			w.t.Fatal("invalid SQL request")
		}
		if request.Sql == controlSelect {
			w.reads++
			rows := [][]any{}
			if w.state != nil {
				rows = append(rows, []any{"state", w.state.Epoch, strconv.FormatInt(w.state.Generation, 10), string(w.state.Payload)})
			}
			return w.reply(r, 200, map[string]any{"rows": rows})
		}
		if request.Transaction == nil || request.Transaction.Id != "dHhu" || request.Seqno != 1 {
			w.t.Fatal("write escaped explicit single transaction")
		}
		if w.failWrite {
			return nil, errors.New("secret DSN in raw transport failure")
		}
		var params map[string]string
		if json.Unmarshal(request.Params, &params) != nil {
			w.t.Fatal("invalid bound parameters")
		}
		generation, err := strconv.ParseInt(params["generation"], 10, 64)
		if err != nil {
			w.t.Fatal(err)
		}
		next := storedState{Epoch: params["epoch"], Generation: generation, Payload: []byte(params["payload"])}
		switch {
		case strings.HasPrefix(request.Sql, "INSERT INTO "):
			w.inserts++
			if w.state != nil {
				return w.reply(r, 409, map[string]any{"error": map[string]any{"code": 409}})
			}
		case strings.HasPrefix(request.Sql, "UPDATE "):
			w.updates++
			if w.state == nil || w.state.Epoch != params["epoch"] || strconv.FormatInt(w.state.Generation, 10) != params["previous"] {
				return w.reply(r, 200, map[string]any{"stats": map[string]any{"rowCountExact": "0"}})
			}
		default:
			w.t.Fatal("unexpected or unsafe mutation SQL")
		}
		w.pending = &next
		return w.reply(r, 200, map[string]any{"stats": map[string]any{"rowCountExact": "1"}})
	}
	if r.Method == http.MethodPost && r.URL.Path == base+"/sessions/own:commit" {
		w.commits++
		var request api.CommitRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.TransactionId != "dHhu" {
			w.t.Fatal("commit lost exact transaction")
		}
		w.state = w.pending
		w.pending = nil
		if w.commitLoss {
			return nil, io.ErrUnexpectedEOF
		}
		if w.emptyCommit {
			return w.reply(r, 200, map[string]any{})
		}
		return w.reply(r, 200, map[string]any{"commitTimestamp": "2026-11-23T10:00:01Z"})
	}
	if r.Method == http.MethodPost && r.URL.Path == base+"/sessions/own:rollback" {
		w.rollbacks++
		w.pending = nil
		return w.reply(r, 200, map[string]any{})
	}
	w.t.Fatalf("unexpected backend RPC %s %s", r.Method, r.URL.Path)
	return nil, errors.New("unexpected RPC")
}

func backendFixture(t *testing.T) (*backendWire, *api.Service, coordinatorBackend) {
	t.Helper()
	wire := &backendWire{t: t, operations: map[string][]string{}, incarnation: "2026-11-23T10:00:00Z"}
	service, err := api.NewService(t.Context(), option.WithHTTPClient(&http.Client{Transport: wire}), option.WithEndpoint("http://127.0.0.1:12345/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	backend, err := newServiceBackend(service, backendTestDatabase)
	if err != nil {
		t.Fatal(err)
	}
	return wire, service, backend
}

func TestServiceBackendBootstrapCASAndDetachedLoad(t *testing.T) {
	wire, _, backend := backendFixture(t)
	wire.pendingPolls = 1
	initial := []byte(`{"revision":0}`)
	state, err := backend.Initialize(t.Context(), initial)
	if err != nil || !epochPattern.MatchString(state.Epoch) || state.Generation != 0 || !bytes.Equal(state.Payload, initial) || wire.submissions != 1 || wire.operationReads != 2 || wire.inserts != 1 || wire.commits != 1 {
		t.Fatalf("bootstrap state=%+v error=%v", state, err)
	}
	state.Payload[0] = '!'
	initial[0] = '!'
	loaded, err := backend.Load(t.Context())
	if err != nil || string(loaded.Payload) != `{"revision":0}` {
		t.Fatal("state retained caller-owned bytes")
	}
	updated, err := backend.CompareAndSwap(t.Context(), loaded, []byte(`{"revision":1}`))
	if err != nil || updated.Generation != 1 || updated.Epoch != loaded.Epoch || wire.updates != 1 || wire.commits != 2 {
		t.Fatalf("CAS=%+v error=%v", updated, err)
	}
	if _, err := backend.CompareAndSwap(t.Context(), loaded, []byte(`{"revision":2}`)); !errors.Is(err, migrate.ErrPlanChanged) || wire.updates != 1 || wire.commits != 2 || wire.rollbacks != 1 {
		t.Fatal("stale CAS mutated or committed")
	}
	if _, err := backend.Initialize(t.Context(), []byte(`{"overwrite":true}`)); err != nil || wire.inserts != 1 || string(wire.state.Payload) != `{"revision":1}` {
		t.Fatal("repeat bootstrap overwrote published authority")
	}
	if wire.deletions != 5 {
		t.Fatalf("owned session cleanup count=%d", wire.deletions)
	}
}

func TestServiceBackendNeverAdoptsExistingEmptyAuthority(t *testing.T) {
	wire, _, backend := backendFixture(t)
	wire.ddl = []string{controlDDL}
	if _, err := backend.Initialize(t.Context(), []byte(`{}`)); !errors.Is(err, ErrControlState) || wire.inserts != 0 || wire.submissions != 0 || wire.commits != 0 {
		t.Fatal("existing empty authority was populated")
	}
}

func TestServiceBackendCanceledBootstrapPreservesUnpublishedAuthority(t *testing.T) {
	wire, _, backend := backendFixture(t)
	wire.pendingPolls = 100
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wire.onOperationRead = cancel
	if _, err := backend.Initialize(ctx, []byte(`{}`)); !errors.Is(err, context.Canceled) || wire.submissions != 1 || wire.inserts != 0 || wire.commits != 0 {
		t.Fatalf("canceled bootstrap published or replayed: %v", err)
	}
	wire.onOperationRead = nil
	if _, err := backend.Initialize(t.Context(), []byte(`{}`)); !errors.Is(err, ErrControlState) || wire.submissions != 1 || wire.inserts != 0 {
		t.Fatal("unpublished authority from canceled bootstrap was silently adopted")
	}
}

func TestServiceBackendConcurrentCreatorOnlyReadsPeerGenesis(t *testing.T) {
	wire, _, backend := backendFixture(t)
	wire.createdByPeer = true
	state, err := backend.Initialize(t.Context(), []byte(`{"overwrite":true}`))
	if err != nil || state.Epoch != backendTestEpoch || string(state.Payload) != `{"peer":true}` || wire.inserts != 0 || wire.commits != 0 || wire.submissions != 1 {
		t.Fatal("losing initializer overwrote peer")
	}
}

func TestServiceBackendCommitLossAndMalformedAckStayUnknown(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(strconv.FormatBool(empty), func(t *testing.T) {
			wire, _, backend := backendFixture(t)
			wire.ddl = []string{controlDDL}
			before := storedState{Epoch: backendTestEpoch, Payload: []byte(`{}`)}
			wire.state = &before
			wire.commitLoss = !empty
			wire.emptyCommit = empty
			_, err := backend.CompareAndSwap(t.Context(), before, []byte(`{"next":true}`))
			if !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || !errors.Is(err, ErrBackend) || wire.commits != 1 || wire.rollbacks != 0 || wire.updates != 1 {
				t.Fatalf("uncertain commit: %v", err)
			}
			loaded, err := backend.Load(t.Context())
			if err != nil || loaded.Generation != 1 || string(loaded.Payload) != `{"next":true}` || wire.commits != 1 {
				t.Fatal("fresh read retried or lost committed state")
			}
		})
	}
}

func TestServiceBackendPrecommitFailureIsRedactedAndRolledBack(t *testing.T) {
	wire, _, backend := backendFixture(t)
	wire.ddl = []string{controlDDL}
	before := storedState{Epoch: backendTestEpoch, Payload: []byte(`{}`)}
	wire.state = &before
	wire.failWrite = true
	_, err := backend.CompareAndSwap(t.Context(), before, []byte(`{"next":true}`))
	if !errors.Is(err, ErrBackend) || errors.Is(err, migrate.ErrCommitOutcomeUnknown) || strings.Contains(err.Error(), "secret") || wire.commits != 0 || wire.rollbacks != 1 || wire.deletions != 1 {
		t.Fatal("precommit failure retried, leaked or was not rolled back")
	}
}

func TestServiceBackendDefinitePrecommitConflictNeverBecomesUnknown(t *testing.T) {
	wire, _, backend := backendFixture(t)
	wire.ddl = []string{controlDDL}
	before := storedState{Epoch: backendTestEpoch, Payload: []byte(`{}`)}
	wire.state, wire.abortBegin = &before, true
	_, err := backend.CompareAndSwap(t.Context(), before, []byte(`{"next":true}`))
	if !errors.Is(err, migrate.ErrPlanChanged) || errors.Is(err, migrate.ErrCommitOutcomeUnknown) || strings.Contains(err.Error(), "private") || wire.commits != 0 || wire.updates != 0 || wire.deletions != 1 {
		t.Fatalf("precommit contention classification=%v", err)
	}
}

func TestServiceBackendRealmAndManagedIncarnationGuards(t *testing.T) {
	wire, service, backend := backendFixture(t)
	service.BasePath = "https://other.invalid/"
	if _, err := backend.Snapshot(t.Context()); !errors.Is(err, ErrControlState) || wire.requests != 0 {
		t.Fatal("mutable endpoint silently changed authority")
	}
	for _, stamp := range []string{"", "2026-01-01T00:00:00.1234567891Z", "2026-01-01T00:00:00+00:60", "0001-01-01T00:00:00+01:00"} {
		wire, service, _ := backendFixture(t)
		service.BasePath = "https://fixture.invalid/"
		wire.incarnation = stamp
		backend, err := newServiceBackend(service, backendTestDatabase)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := backend.Snapshot(t.Context()); !errors.Is(err, ErrControlState) {
			t.Fatalf("managed incarnation %q accepted", stamp)
		}
	}
	wire, _, backend = backendFixture(t)
	wire.incarnation = ""
	if _, err := backend.Snapshot(t.Context()); err != nil {
		t.Fatal("explicit loopback emulator missing creation time refused")
	}
}

func TestServiceBackendControlDefinitionIsStructural(t *testing.T) {
	for _, tc := range []struct{ name, ddl string }{
		{"wrong length", strings.Replace(controlDDL, "STRING(32)", "STRING(33)", 1)},
		{"nullable", strings.Replace(controlDDL, "`Payload` STRING(MAX) NOT NULL", "`Payload` STRING(MAX)", 1)},
		{"reordered PK", strings.Replace(controlDDL, "`Slot` ASC", "`Epoch` ASC", 1)},
		{"extra column", strings.Replace(controlDDL, "`Payload` STRING(MAX)", "`Extra` BOOL, `Payload` STRING(MAX)", 1)},
		{"case collision", strings.ReplaceAll(controlDDL, "GoMigrateControl", "gomigratecontrol")},
		{"condition", strings.Replace(controlDDL, "CREATE TABLE ", "CREATE TABLE IF NOT EXISTS ", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire, _, backend := backendFixture(t)
			wire.ddl = []string{tc.ddl}
			if _, err := backend.Load(t.Context()); !errors.Is(err, ErrControlState) || wire.reads != 0 {
				t.Fatal("incompatible authority reached data reads")
			}
		})
	}
	for _, ddl := range []string{
		"CREATE TABLE Innocent (GoMigrateControl INT64) PRIMARY KEY (GoMigrateControl)",
		"CREATE VIEW Observer SQL SECURITY INVOKER AS SELECT * FROM GoMigrateControl",
		"CREATE CHANGE STREAM Monitor FOR ALL",
	} {
		if present, err := verifyControlSnapshot([]string{controlDDL, ddl}); err != nil || !present {
			t.Fatalf("unrelated/monitoring schema affected coordinator: %v", err)
		}
	}
}
