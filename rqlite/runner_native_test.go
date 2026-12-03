// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/rqlite"
)

func TestRunnerNativeRestoreApproval(t *testing.T) {
	f := newExclusiveRqliteFixture(t)
	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		t.Fatal(err)
	}
	token := hex.EncodeToString(entropy[:])
	name := "gm_runner_" + token[:24]
	g0 := rqlite.Target{DeploymentID: "stage-a", RestoreGeneration: token}
	gpre := rqlite.Target{DeploymentID: "stage-a", RestoreGeneration: strings.Repeat("a", 64)}
	g1 := rqlite.Target{DeploymentID: "stage-a", RestoreGeneration: strings.Repeat("b", 64)}
	t.Logf("project=go-migrate owner=%s run=%s objects=gomigrate_target,gomigrate_events,%s; exclusive whole-node restore; bounded snapshots in memory; cleanup only after control/schema/row ownership checks", t.Name(), token, name)
	empty := f.snapshot()
	client, err := rqlite.NewClient(f.endpoint, f.http)
	if err != nil {
		t.Fatal(err)
	}
	b0, err := client.Enroll(f.ctx, g0)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := rqlite.ParseCatalog(fstest.MapFS{
		"1_owned.up.sql":   {Data: []byte("CREATE TABLE " + name + " (id INTEGER PRIMARY KEY, owner TEXT NOT NULL)")},
		"1_owned.down.sql": {Data: []byte("DROP TABLE " + name)},
	})
	if err != nil {
		t.Fatal(err)
	}
	makeRunner := func(c *rqlite.Client, target rqlite.Target) *rqlite.Runner {
		t.Helper()
		r, err := rqlite.NewRunner(c, target, catalog, rqlite.RunnerOptions{MarkedOwnership: true})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	old := makeRunner(client, g0)
	if err := old.Initialize(f.ctx); err != nil {
		t.Fatal(err)
	}
	owned := b0
	controlSchema := f.controlSchema("gomigrate_target", "gomigrate_events")
	ownedSchema := controlSchema
	rowInserted := false
	verifyOwned := func() bool {
		if !f.owns(client, owned, ownedSchema) {
			return false
		}
		return !rowInserted || f.ownsRow(name, token)
	}
	t.Cleanup(func() {
		if !verifyOwned() {
			t.Error("retained native runner fixture: control/schema/row ownership not verified")
			return
		}
		f.load(empty)
		f.assertEmpty()
	})
	approved0, err := old.Plan(f.ctx, migrate.Up)
	if err != nil || approved0.ID == "" {
		t.Fatal("cannot approve original-generation migration")
	}
	backup0 := f.snapshot()
	bpre, err := client.Rebind(f.ctx, b0, gpre)
	if err != nil {
		t.Fatal(err)
	}
	owned = bpre
	if !verifyOwned() {
		t.Fatal("pre-restore binding/schema ownership not verified")
	}
	f.load(backup0)
	owned = b0
	if !verifyOwned() {
		t.Fatal("same-endpoint restore failed to reinstate original binding")
	}
	b1, err := client.Rebind(f.ctx, b0, g1)
	if err != nil {
		t.Fatal(err)
	}
	owned = b1
	fresh := makeRunner(client, g1)
	if _, err := old.Execute(f.ctx, migrate.Up, approved0.ID); !errors.Is(err, migrate.ErrApprovalTarget) {
		t.Fatal("old runner must refuse restored migration approval after external generation rotation")
	}
	if _, err := fresh.Execute(f.ctx, migrate.Up, approved0.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("fresh-generation runner must refuse the old approved plan ID")
	}
	if !verifyOwned() || len(f.sql(true, "SELECT seq FROM main.gomigrate_events")[0].Values) != 0 {
		t.Fatal("stale approval refusals changed restored schema/history")
	}
	if _, err := fresh.Receipt(f.ctx, approved0.ID); !errors.Is(err, rqlite.ErrReceiptUnavailable) {
		t.Fatal("old approval unexpectedly has a current-generation receipt")
	}
	approved, err := fresh.Plan(f.ctx, migrate.Up)
	if err != nil || approved.ID == "" || approved.ID == approved0.ID || approved.Binding != b1 {
		t.Fatal("fresh generation did not produce a distinct bound approval")
	}
	// Both clients approve the same snapshot. Rotate its journal state with the
	// ordinary client only after the contender has prepared its execute request.
	// Forwarding that stale batch exercises the real atomic journal CAS, not a
	// preflight refusal. The successful ordinary apply owns subsequent cleanup.
	dispatched, winnerApplied, sqlRollback := 0, false, false
	contenderHTTP := &http.Client{Timeout: 10 * time.Second, Transport: targetNativeRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/db/execute" {
			return f.http.Transport.RoundTrip(req)
		}
		dispatched++
		if dispatched != 1 {
			return nil, errors.New("unexpected extra native contender write")
		}
		if _, err := fresh.Execute(f.ctx, migrate.Up, approved.ID); err != nil {
			return nil, errors.New("competing native apply failed")
		}
		winnerApplied = true
		res, err := f.http.Transport.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(res.Body, (128<<10)+1))
		_ = res.Body.Close()
		if readErr != nil || len(body) > 128<<10 {
			return nil, errors.New("bounded native contender response failed")
		}
		res.Body = io.NopCloser(bytes.NewReader(body))
		var result struct {
			Results []rqliteResult `json:"results"`
		}
		if res.StatusCode == http.StatusOK && json.Unmarshal(body, &result) == nil && len(result.Results) > 0 {
			sqlRollback = result.Results[len(result.Results)-1].Error == "integer overflow"
		}
		return res, nil
	})}
	contenderClient, err := rqlite.NewClient(f.endpoint, contenderHTTP)
	if err != nil {
		t.Fatal(err)
	}
	contender := makeRunner(contenderClient, g1)
	_, err = contender.Execute(f.ctx, migrate.Up, approved.ID)
	if !errors.Is(err, migrate.ErrPlanChanged) || errors.Is(err, migrate.ErrCommitOutcomeUnknown) || !winnerApplied || dispatched != 1 || !sqlRollback {
		t.Fatal("native interleaved loser must reach execute and return certain SQL rollback; winner commits once")
	}
	ownedSchema = f.createdSchema(controlSchema, name, approved.SQL)
	f.sql(false, []any{"INSERT INTO main." + name + " (id,owner) VALUES (?,?)", 1, token})
	rowInserted = true
	if !verifyOwned() {
		t.Fatal("fresh apply did not leave the independently verified owned row")
	}
	receipt, err := fresh.Receipt(f.ctx, approved.ID)
	if err != nil || receipt.PlanID != approved.ID || receipt.Version != approved.Version || receipt.Direction != migrate.Up || receipt.Binding != b1 || receipt.JournalEpoch != approved.JournalEpoch || receipt.Revision != approved.Revision+1 {
		t.Fatal("fresh apply lacks matching durable receipt")
	}
	if len(f.sql(true, "SELECT seq FROM main.gomigrate_events")[0].Values) != 1 {
		t.Fatal("fresh apply must commit exactly one journal event")
	}
	t.Logf("same-endpoint backup/load rejected old migration approval; real interleaved CAS loser rolled back; fresh marked winner and independent row/receipt verified; backup bytes=%d", len(backup0))
}

// A restore test needs a whole exclusively owned node, not merely a randomly
// named table in a shared fixture. The owner separately coordinates all users.
type exclusiveRqliteFixture struct {
	t        *testing.T
	ctx      context.Context
	endpoint string
	http     *http.Client
}

func newExclusiveRqliteFixture(t *testing.T) *exclusiveRqliteFixture {
	t.Helper()
	if os.Getenv("GOMIGRATE_TEST_RQLITE_RESTORE") != "1" {
		t.Skip("set GOMIGRATE_TEST_RQLITE_RESTORE=1 only for an exclusively owned disposable node")
	}
	endpoint := os.Getenv("GOMIGRATE_TEST_RQLITE_URL")
	u, err := url.Parse(endpoint)
	if err != nil || os.Getenv("GOMIGRATE_TEST_RQLITE_DISPOSABLE") != "1" || u.Scheme != "http" || u.User != nil || u.Port() == "" || !net.ParseIP(u.Hostname()).IsLoopback() || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		t.Fatal("native restore requires explicit disposable numeric-loopback HTTP endpoint")
	}
	if !slices.Contains(os.Args[1:], "-test.run=^"+t.Name()+"$") {
		t.Fatal("whole-node restore requires its exact anchored test selection and no concurrent fixture users")
	}
	switch t.Name() {
	case "TestRunnerNativeRestoreApproval", "TestTargetNativeRestoreGeneration", "TestCLINativeRestoreApproval", "TestNativeRestoreWriteWindow":
	default:
		t.Fatal("whole-node restore requires a dedicated native restore test")
	}
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	f := &exclusiveRqliteFixture{t: t, ctx: ctx, endpoint: endpoint, http: &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	f.assertEmpty()
	return f
}

func (f *exclusiveRqliteFixture) request(method, path, contentType string, body []byte, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(f.ctx, method, f.endpoint+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := f.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(data)) > limit || res.StatusCode != http.StatusOK || res.Trailer.Get("X-STREAM-ERROR") != "" {
		return nil, fmt.Errorf("bounded native request failed")
	}
	return data, nil
}

func (f *exclusiveRqliteFixture) sqlAt(path string, statements ...any) ([]rqliteResult, error) {
	body, err := json.Marshal(statements)
	if err != nil {
		return nil, errors.New("cannot encode native fixture SQL")
	}
	data, err := f.request(http.MethodPost, path, "application/json", body, 128<<10)
	if err != nil {
		return nil, errors.New("native fixture SQL request failed")
	}
	var result struct {
		Error   string         `json:"error"`
		Results []rqliteResult `json:"results"`
	}
	if json.Unmarshal(data, &result) != nil || result.Error != "" || len(result.Results) != len(statements) {
		return nil, errors.New("native fixture SQL returned invalid envelope")
	}
	for _, row := range result.Results {
		if row.Error != "" {
			return nil, errors.New("native fixture SQL returned an error")
		}
	}
	return result.Results, nil
}

func (f *exclusiveRqliteFixture) sql(read bool, statements ...any) []rqliteResult {
	f.t.Helper()
	path := "/db/execute?transaction"
	if read {
		path = "/db/query?level=strong"
	}
	rows, err := f.sqlAt(path, statements...)
	if err != nil {
		f.t.Fatal(err)
	}
	return rows
}

func (f *exclusiveRqliteFixture) controlSchema(names ...string) [][]any {
	f.t.Helper()
	rows := f.schema()
	if len(rows) != len(names) {
		f.t.Fatal("unexpected control schema; retained for owner inspection")
	}
	expected := make(map[string]bool, len(names))
	for _, name := range names {
		expected[name] = true
	}
	for _, row := range rows {
		if len(row) != 4 || row[0] != "table" || row[1] != row[2] {
			f.t.Fatal("unexpected control object; retained for owner inspection")
		}
		name, ok := row[1].(string)
		if !ok || !expected[name] {
			f.t.Fatal("unexpected control object; retained for owner inspection")
		}
		delete(expected, name)
	}
	if len(expected) != 0 {
		f.t.Fatal("control namespace incomplete")
	}
	return rows
}

func (f *exclusiveRqliteFixture) owns(client *rqlite.Client, expected rqlite.Binding, schema [][]any) bool {
	binding, err := client.InspectBinding(f.ctx, expected.Target)
	if err != nil || binding != expected || !reflect.DeepEqual(f.schema(), schema) {
		return false
	}
	metadata := f.sql(true, "PRAGMA main.user_version", "PRAGMA main.application_id")
	return metadata[0].scalar() == float64(0) && metadata[1].scalar() == float64(0)
}

func (f *exclusiveRqliteFixture) ownsRow(table, token string) bool {
	return reflect.DeepEqual(f.sql(true, "SELECT id,owner FROM main."+table)[0].Values, [][]any{{float64(1), token}})
}

// Adopt only the single exact reviewed application definition, retaining every
// control object's complete definition in the subsequent cleanup whitelist.
func (f *exclusiveRqliteFixture) createdSchema(controlSchema [][]any, table, reviewedSQL string) [][]any {
	f.t.Helper()
	created := f.schema()
	if len(created) != len(controlSchema)+1 {
		f.t.Fatal("unexpected post-apply schema; retained for owner inspection")
	}
	stored := strings.Replace(reviewedSQL, `CREATE TABLE "main".`, "CREATE TABLE ", 1)
	controls, found := make([][]any, 0, len(controlSchema)), false
	for _, row := range created {
		if len(row) == 4 && row[0] == "table" && row[1] == table && row[2] == table && row[3] == stored {
			found = true
		} else {
			controls = append(controls, row)
		}
	}
	if !found || !reflect.DeepEqual(controls, controlSchema) {
		f.t.Fatal("applied object differs from reviewed SQL or control ownership changed")
	}
	return created
}

func (f *exclusiveRqliteFixture) schema() [][]any {
	return f.sql(true, "SELECT type,name,tbl_name,sql FROM main.sqlite_schema ORDER BY type,name")[0].Values
}

func (f *exclusiveRqliteFixture) assertEmpty() {
	f.t.Helper()
	if len(f.schema()) != 0 {
		f.t.Fatal("exclusive restore fixture must have no schema objects; retained for owner inspection")
	}
	metadata := f.sql(true, "PRAGMA main.user_version", "PRAGMA main.application_id")
	if metadata[0].scalar() != float64(0) || metadata[1].scalar() != float64(0) {
		f.t.Fatal("exclusive restore fixture must have default application metadata")
	}
}

func (f *exclusiveRqliteFixture) snapshot() []byte {
	f.t.Helper()
	data, err := f.request(http.MethodGet, "/db/backup", "", nil, 1<<20)
	if err != nil || !bytes.HasPrefix(data, []byte("SQLite format 3\x00")) {
		f.t.Fatal("bounded in-memory SQLite backup failed")
	}
	return data
}

func (f *exclusiveRqliteFixture) load(backup []byte) {
	f.t.Helper()
	data, err := f.request(http.MethodPost, "/db/load", "application/octet-stream", backup, 128<<10)
	if err != nil {
		f.t.Fatal("bounded native binary restore failed")
	}
	var result struct {
		Error   string         `json:"error"`
		Results []rqliteResult `json:"results"`
	}
	if json.Unmarshal(data, &result) != nil || result.Error != "" {
		f.t.Fatal("native binary restore returned an invalid envelope")
	}
	for _, row := range result.Results {
		if row.Error != "" {
			f.t.Fatal("native binary restore returned an error")
		}
	}
}
