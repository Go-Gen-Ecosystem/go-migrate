// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-gen-ecosystem/go-migrate/internal/cli"
	"github.com/go-gen-ecosystem/go-migrate/rqlite"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type rqliteCLIEnvelope struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data"`
	Error *struct {
		Code, Message string
		Codes         []string `json:"codes"`
	} `json:"error"`
}

type rqliteCLIPlan struct {
	PlanID        string `json:"plan_id"`
	Direction     string `json:"direction"`
	OwnershipMode string `json:"ownership_mode"`
	Warning       string `json:"warning"`
	Target        struct {
		Endpoint          string `json:"endpoint"`
		DeploymentID      string `json:"deployment_id"`
		RestoreGeneration string `json:"restore_generation"`
		Instance          string `json:"instance"`
		BindingRevision   int64  `json:"binding_revision"`
		JournalEpoch      string `json:"journal_epoch"`
		JournalRevision   int64  `json:"journal_revision"`
	} `json:"target"`
	Migrations []struct {
		Statements        []string `json:"statements"`
		AutomaticRollback bool     `json:"automatic_rollback"`
	} `json:"migrations"`
}

type rqliteCLIFixture struct {
	w                     *targetWire
	mu                    sync.Mutex
	env                   map[string]string
	config, dir, endpoint string
}

func newRqliteCLIFixture(t *testing.T) *rqliteCLIFixture {
	t.Helper()
	f := &rqliteCLIFixture{w: newTargetWire(t)}
	t.Logf("project=go-migrate owner=%s resource=planned private httptest listener and temporary source directory; lifetime=test; termination=close MCP children, close server, close SQLite, testing directory cleanup", t.Name())
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		f.mu.Lock()
		response, err := f.w.RoundTrip(req)
		f.mu.Unlock()
		if err != nil {
			http.Error(out, "test SQLite transport failure", http.StatusInternalServerError)
			return
		}
		defer func() { _ = response.Body.Close() }()
		out.Header().Set("Content-Type", "application/json")
		out.WriteHeader(response.StatusCode)
		if _, err := io.Copy(out, response.Body); err != nil {
			t.Errorf("write owned fixture response: %v", err)
		}
	}))
	t.Logf("project=go-migrate owner=%s resource=httptest listener address=%s; termination=Server.Close", t.Name(), server.Listener.Addr())
	server.Start()
	t.Cleanup(func() { t.Log("closing test-owned rqlite HTTP listener"); server.Close() })
	f.endpoint = server.URL
	f.dir = t.TempDir()
	t.Logf("project=go-migrate owner=%s resource=temporary catalog path=%s; termination=testing cleanup", t.Name(), f.dir)
	f.config = filepath.Join(f.dir, ".gomigrate.yaml")
	for name, body := range map[string]string{
		".gomigrate.yaml":   "{}\n",
		"1_events.up.sql":   `CREATE TABLE events (id INTEGER PRIMARY KEY, message TEXT)`,
		"1_events.down.sql": `DROP TABLE events`,
	} {
		if err := os.WriteFile(filepath.Join(f.dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.env = map[string]string{
		"GOMIGRATE_DRIVER": "rqlite", "GOMIGRATE_DSN": f.endpoint,
		"GOMIGRATE_RQLITE_DEPLOYMENT_ID":      "stage-a",
		"GOMIGRATE_RQLITE_RESTORE_GENERATION": strings.Repeat("a", 64),
	}
	return f
}

func (f *rqliteCLIFixture) args(args ...string) []string {
	return append([]string{"--config", f.config, "--dir", f.dir, "-o", "json"}, args...)
}

func (f *rqliteCLIFixture) run(t *testing.T, args ...string) (rqliteCLIEnvelope, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := cli.Run(t.Context(), "default-rqlite-fixture", f.args(args...), &stdout, &stderr, func(key string) (string, bool) { value, ok := f.env[key]; return value, ok })
	var envelope rqliteCLIEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatalf("CLI returned no JSON envelope: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	return envelope, code
}

func (f *rqliteCLIFixture) success(t *testing.T, args ...string) rqliteCLIEnvelope {
	t.Helper()
	e, code := f.run(t, args...)
	if code != cli.ExitOK || !e.OK || e.Error != nil {
		t.Fatalf("CLI %v failed: code=%d error=%+v data=%s", args, code, e.Error, e.Data)
	}
	return e
}

func rqlitePlanJSON(t *testing.T, e rqliteCLIEnvelope) rqliteCLIPlan {
	t.Helper()
	var p rqliteCLIPlan
	if err := json.Unmarshal(e.Data, &p); err != nil || len(p.PlanID) != 64 || len(p.Migrations) != 1 || len(p.Migrations[0].Statements) != 1 {
		t.Fatalf("incomplete native plan JSON: %s (%v)", e.Data, err)
	}
	return p
}

func (f *rqliteCLIFixture) snapshot() string { f.mu.Lock(); defer f.mu.Unlock(); return f.w.snapshot() }

func (f *rqliteCLIFixture) count(t *testing.T, query string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return runnerCount(t, f.w, query)
}

func (f *rqliteCLIFixture) client(t *testing.T) *rqlite.Client {
	t.Helper()
	transport := &http.Transport{Proxy: nil}
	t.Cleanup(transport.CloseIdleConnections)
	c, err := rqlite.NewClient(f.endpoint, &http.Client{Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRqliteCLIApprovedWorkflow(t *testing.T) {
	f := newRqliteCLIFixture(t)
	f.success(t, "rqlite-target", "enroll")
	inspected := f.success(t, "rqlite-target", "inspect")
	if !strings.Contains(string(inspected.Data), f.env["GOMIGRATE_RQLITE_RESTORE_GENERATION"]) {
		t.Fatal("operator inspection omitted external generation")
	}
	f.success(t, "bootstrap")
	p := rqlitePlanJSON(t, f.success(t, "--rqlite-marked-ownership", "up", "--dry-run"))
	if p.OwnershipMode != "marked" || p.Warning == "" || !p.Migrations[0].AutomaticRollback || p.Target.Endpoint != f.endpoint || p.Target.DeploymentID != "stage-a" || p.Target.RestoreGeneration != f.env["GOMIGRATE_RQLITE_RESTORE_GENERATION"] || len(p.Target.Instance) != 64 || len(p.Target.JournalEpoch) != 64 || !strings.Contains(p.Migrations[0].Statements[0], "CHECK") {
		t.Fatalf("review omitted exact target, SQL or ownership contract: %s", p.PlanID)
	}
	var text, diagnostics bytes.Buffer
	code := cli.Run(t.Context(), "default-rqlite-fixture", f.args("--rqlite-marked-ownership", "up", "--sql", "-o", "text"), &text, &diagnostics, func(key string) (string, bool) { value, ok := f.env[key]; return value, ok })
	if code != cli.ExitOK || !strings.Contains(strings.ToLower(text.String()), "rqlite") || !strings.Contains(text.String(), p.Target.RestoreGeneration) || !strings.Contains(text.String(), p.Migrations[0].Statements[0]) {
		t.Fatalf("text review omitted native dialect, generation or exact SQL: %s; error=%s", text.String(), diagnostics.String())
	}
	before := f.snapshot()
	if e, code := f.run(t, "--rqlite-marked-ownership", "up"); code == cli.ExitOK || e.Error == nil || f.snapshot() != before {
		t.Fatal("CLI apply without --expect-plan mutated state")
	}
	f.success(t, "--rqlite-marked-ownership", "up", "--expect-plan", p.PlanID)
	c := f.client(t)
	observed, err := c.InspectTable(t.Context(), "events")
	if err != nil || !observed.Exists || !strings.Contains(observed.SQL, "CHECK") {
		t.Fatalf("strong schema observation missed committed marked CREATE: %+v %v", observed, err)
	}
	receipt := f.success(t, "receipt", "--plan-id", p.PlanID)
	var evidence struct {
		Found, Inconclusive bool
		PlanID              string `json:"plan_id"`
		Receipt             *struct {
			PlanID string `json:"plan_id"`
		} `json:"receipt"`
	}
	if err := json.Unmarshal(receipt.Data, &evidence); err != nil || !evidence.Found || evidence.Inconclusive || evidence.Receipt == nil || evidence.Receipt.PlanID != p.PlanID {
		t.Fatalf("CLI lost exact positive commit receipt: %s (%v)", receipt.Data, err)
	}
	down := rqlitePlanJSON(t, f.success(t, "--rqlite-marked-ownership", "down", "--dry-run"))
	f.success(t, "--rqlite-marked-ownership", "down", "--expect-plan", down.PlanID)
	if f.count(t, `SELECT count(*) FROM main.sqlite_schema WHERE name='events'`) != 0 || f.count(t, `SELECT count(*) FROM main.gomigrate_events`) != 2 {
		t.Fatal("marked CLI rollback did not commit DDL/history together")
	}
	stale := rqlitePlanJSON(t, f.success(t, "--rqlite-marked-ownership", "up", "--dry-run"))
	binding, err := c.InspectBinding(t.Context(), targetForTest())
	if err != nil {
		t.Fatal(err)
	}
	next := targetForTest()
	next.RestoreGeneration = strings.Repeat("b", 64)
	f.env["GOMIGRATE_RQLITE_RESTORE_GENERATION"] = next.RestoreGeneration
	before = f.snapshot()
	rebindPreview := f.success(t, "rqlite-target", "rebind", "--from-generation", binding.Target.RestoreGeneration)
	var rebind struct {
		PlanID        string `json:"plan_id"`
		NewGeneration string `json:"new_generation"`
	}
	if err := json.Unmarshal(rebindPreview.Data, &rebind); err != nil || len(rebind.PlanID) != 64 || rebind.NewGeneration != next.RestoreGeneration || f.snapshot() != before {
		t.Fatalf("operator rebind preview omitted identity or mutated state: %s (%v)", rebindPreview.Data, err)
	}
	if e, code := f.run(t, "rqlite-target", "rebind", "--from-generation", binding.Target.RestoreGeneration, "--expect-plan", strings.Repeat("0", 64)); code == cli.ExitOK || e.Error == nil || f.snapshot() != before {
		t.Fatalf("unapproved operator rebind changed identity: %+v", e.Error)
	}
	f.success(t, "rqlite-target", "rebind", "--from-generation", binding.Target.RestoreGeneration, "--expect-plan", rebind.PlanID)
	rotated, err := c.InspectBinding(t.Context(), next)
	if err != nil || rotated.Target != next || rotated.Instance != binding.Instance || rotated.Revision != binding.Revision+1 {
		t.Fatalf("approved operator rebind failed to rotate exact binding: %+v %v", rotated, err)
	}
	f.success(t, "rqlite-target", "inspect")
	before = f.snapshot()
	if e, code := f.run(t, "--rqlite-marked-ownership", "up", "--expect-plan", stale.PlanID); code == cli.ExitOK || e.Error == nil || e.Error.Code != "plan_changed" || f.snapshot() != before {
		t.Fatalf("stale generation review accepted: %+v", e.Error)
	}
	fresh := rqlitePlanJSON(t, f.success(t, "--rqlite-marked-ownership", "up", "--dry-run"))
	if fresh.PlanID == stale.PlanID || fresh.Target.RestoreGeneration != next.RestoreGeneration {
		t.Fatal("fresh external generation reused old approval")
	}
	f.success(t, "--rqlite-marked-ownership", "up", "--expect-plan", fresh.PlanID)
}

const rqliteMCPChildSwitch = "GOMIGRATE_TEST_RQLITE_CLI_CHILD"

func TestRqliteCLIMCPProcess(t *testing.T) {
	if os.Getenv(rqliteMCPChildSwitch) != "1" {
		return
	}
	i := slices.Index(os.Args, "--")
	if i < 0 || i+1 >= len(os.Args) {
		t.Fatal("missing owned MCP child arguments")
	}
	os.Exit(cli.Run(t.Context(), "default-rqlite-child", os.Args[i+1:], os.Stdout, os.Stderr, os.LookupEnv))
}

func (f *rqliteCLIFixture) mcp(t *testing.T, grantFlags ...string) *mcp.ClientSession {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
	t.Cleanup(cancel)
	args := append([]string{"-test.run=^TestRqliteCLIMCPProcess$", "--"}, f.args(append([]string{"--rqlite-marked-ownership", "mcp"}, grantFlags...)...)...)
	cmd := exec.CommandContext(ctx, executable, args...)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(key, "GOMIGRATE_") && key != "DATABASE_URL" {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	for key, value := range f.env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Env = append(cmd.Env, rqliteMCPChildSwitch+"=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	t.Logf("project=go-migrate owner=%s resource=planned test executable MCP stdio child; endpoint=%s; termination=ClientSession.Close stdin and CommandTransport wait", t.Name(), f.endpoint)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "rqlite-default-agent"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect actual MCP stdio CLI: %v; stderr=%s", err, stderr.String())
	}
	t.Logf("project=go-migrate owner=%s resource=MCP child pid=%d started=%s; termination=close stdin and wait", t.Name(), cmd.Process.Pid, time.Now().UTC().Format(time.RFC3339Nano))
	t.Cleanup(func() {
		t.Logf("closing test-owned MCP child pid=%d", cmd.Process.Pid)
		if err := session.Close(); err != nil {
			t.Errorf("close MCP child: %v", err)
		}
		if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
			t.Errorf("owned MCP child pid=%d did not exit", cmd.Process.Pid)
		}
	})
	return session
}

func rqliteMCPCall(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) (rqliteCLIEnvelope, bool) {
	t.Helper()
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("MCP %s call failed: %v", name, err)
	}
	body, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var envelope rqliteCLIEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("MCP %s omitted structured envelope: %s", name, body)
	}
	return envelope, result.IsError
}

func TestRqliteMCPRequiresFreshOneShotStartupGrant(t *testing.T) {
	f := newRqliteCLIFixture(t)
	f.success(t, "rqlite-target", "enroll")
	f.success(t, "bootstrap")
	preview := f.mcp(t)
	e, failed := rqliteMCPCall(t, preview, "plan", nil)
	if failed || !e.OK {
		t.Fatalf("MCP plan failed: %+v", e.Error)
	}
	p := rqlitePlanJSON(t, e)
	before := f.snapshot()
	approval := map[string]any{"confirm": true, "plan_id": p.PlanID}
	e, failed = rqliteMCPCall(t, preview, "apply", approval)
	if !failed || e.Error == nil || e.Error.Code != "operator_approval_required" || f.snapshot() != before {
		t.Fatalf("agent self-approved native apply: %+v", e.Error)
	}
	listed, err := preview.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range listed.Tools {
		if strings.Contains(tool.Name, "target") || tool.Name == "bootstrap" || tool.Name == "receipt" {
			t.Fatalf("operator capability exposed through MCP: %s", tool.Name)
		}
	}
	granted := f.mcp(t, "--approve-apply", p.PlanID)
	c := f.client(t)
	binding, err := c.InspectBinding(t.Context(), targetForTest())
	if err != nil {
		t.Fatal(err)
	}
	next := targetForTest()
	next.RestoreGeneration = strings.Repeat("c", 64)
	if _, err := c.Rebind(t.Context(), binding, next); err != nil {
		t.Fatal(err)
	}
	before = f.snapshot()
	e, failed = rqliteMCPCall(t, granted, "apply", approval)
	if !failed || e.Error == nil || e.Error.Code != "plan_changed" || !slices.Contains(e.Error.Codes, "approval_target_unavailable") || f.snapshot() != before {
		t.Fatalf("old process/grant crossed restore generation: %+v", e.Error)
	}
	e, failed = rqliteMCPCall(t, granted, "apply", approval)
	if !failed || e.Error == nil || e.Error.Code != "operator_approval_required" {
		t.Fatalf("failed stale attempt retained startup grant: %+v", e.Error)
	}
	f.env["GOMIGRATE_RQLITE_RESTORE_GENERATION"] = next.RestoreGeneration
	fresh := rqlitePlanJSON(t, f.success(t, "--rqlite-marked-ownership", "up", "--dry-run"))
	operator := f.mcp(t, "--approve-apply", fresh.PlanID)
	e, failed = rqliteMCPCall(t, operator, "apply", map[string]any{"confirm": true, "plan_id": fresh.PlanID})
	if failed || !e.OK {
		t.Fatalf("fresh operator grant could not apply: %+v", e.Error)
	}
	if f.count(t, `SELECT count(*) FROM main.sqlite_schema WHERE name='events'`) != 1 || f.count(t, `SELECT count(*) FROM main.gomigrate_events`) != 1 {
		t.Fatal("MCP grant did not commit actual table and history")
	}
	e, failed = rqliteMCPCall(t, operator, "apply", map[string]any{"confirm": true, "plan_id": fresh.PlanID})
	if !failed || e.Error == nil || e.Error.Code != "operator_approval_required" {
		t.Fatalf("startup grant was reusable: %+v", e.Error)
	}
}
