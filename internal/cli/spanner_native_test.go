// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	api "google.golang.org/api/spanner/v1"
)

type spannerCLIFixture struct {
	ctx                                 context.Context
	service                             *api.Service
	transport                           *http.Transport
	endpoint, database, suffix, session string
}

func spannerCLINativeFixture(t *testing.T) *spannerCLIFixture {
	t.Helper()
	base := os.Getenv("GOMIGRATE_TEST_SPANNER_CLI_DATABASE")
	if base == "" {
		t.Skip("explicit disposable Spanner CLI fixture not configured")
	}
	endpoint := os.Getenv("GOMIGRATE_TEST_SPANNER_ENDPOINT")
	address, err := url.Parse(endpoint)
	if err != nil || address.Scheme != "http" || address.Hostname() == "" || address.Port() == "" || address.Path != "" || address.RawQuery != "" || address.Fragment != "" || address.User != nil || os.Getenv("GOMIGRATE_TEST_SPANNER_DISPOSABLE") != "1" || !regexp.MustCompile(`^projects/[a-z0-9][a-z0-9.:\-]*/instances/[a-z][a-z0-9-]*/databases/[a-z][a-z0-9_-]*$`).MatchString(base) {
		t.Fatal("Spanner CLI proof requires explicit disposable numeric loopback fixture")
	}
	ip := net.ParseIP(address.Hostname())
	if ip == nil || !ip.IsLoopback() {
		t.Fatal("Spanner CLI proof refuses another route")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	var random [8]byte
	if _, err = rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(random[:])
	parent, _, _ := strings.Cut(base, "/databases/")
	f := &spannerCLIFixture{ctx: ctx, endpoint: endpoint, database: parent + "/databases/clispanner_" + suffix, suffix: suffix}
	t.Logf("project=go-migrate owner=%s run=%s database=%s tables=CLISpanner* and GoMigrateControl; lifetime=this test; cleanup=close own clients/session then identity-check/drop exact acknowledged random database; emulator/baseDB retained", t.Name(), suffix, f.database)
	f.transport = &http.Transport{Proxy: nil, DisableCompression: true, DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
		if target != address.Host {
			return nil, errors.New("Spanner CLI observer refused another endpoint")
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, target)
	}}
	t.Cleanup(f.transport.CloseIdleConnections)
	client := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: spannerCLITransport(func(r *http.Request) (*http.Response, error) {
		creation := r.Method == http.MethodPost && r.URL.Path == "/v1/"+parent+"/databases"
		within := r.URL.Path == "/v1/"+f.database || strings.HasPrefix(r.URL.Path, "/v1/"+f.database+"/") || creation
		if r.URL.Host != address.Host || r.Header.Get("Authorization") != "" || !within {
			return nil, errors.New("Spanner CLI observer escaped owned namespace or used authentication")
		}
		if creation {
			raw, e := io.ReadAll(r.Body)
			if e != nil {
				return nil, e
			}
			_ = r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var body api.CreateDatabaseRequest
			if json.Unmarshal(raw, &body) != nil || body.CreateStatement != "CREATE DATABASE clispanner_"+suffix || body.DatabaseDialect != "GOOGLE_STANDARD_SQL" {
				return nil, errors.New("Spanner CLI refused another database creation")
			}
		}
		return f.transport.RoundTrip(r)
	})}
	f.service, err = api.NewService(ctx, option.WithHTTPClient(client), option.WithEndpoint(endpoint+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	created := false
	t.Cleanup(func() {
		if !created {
			return
		}
		cleanup, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		defer stop()
		t.Logf("retiring exclusive CLI test database %s after exact identity check", f.database)
		current, e := f.service.Projects.Instances.Databases.Get(f.database).Context(cleanup).Do()
		if e != nil || current.Name != f.database || current.DatabaseDialect != "GOOGLE_STANDARD_SQL" {
			t.Error("CLI test DB identity uncertain; retaining")
			return
		}
		if f.session != "" {
			if _, e = f.service.Projects.Instances.Databases.Sessions.Delete(f.session).Context(cleanup).Do(); e != nil {
				t.Error("CLI observer session cleanup failed")
				return
			}
		}
		if _, e = f.service.Projects.Instances.Databases.DropDatabase(f.database).Context(cleanup).Do(); e != nil {
			t.Error("CLI test DB cleanup failed")
			return
		}
		_, e = f.service.Projects.Instances.Databases.Get(f.database).Context(cleanup).Do()
		var apiError *googleapi.Error
		if !errors.As(e, &apiError) || apiError.Code != 404 {
			t.Error("CLI test DB absence unconfirmed")
		} else {
			t.Log("exclusive CLI test DB and all descendants verified absent")
		}
	})
	operation, err := f.service.Projects.Instances.Databases.Create(parent, &api.CreateDatabaseRequest{CreateStatement: "CREATE DATABASE clispanner_" + suffix, DatabaseDialect: "GOOGLE_STANDARD_SQL"}).Context(ctx).Do()
	if err != nil || operation == nil || !operation.Done || operation.Error != nil {
		t.Fatal("create exclusive local CLI database")
	}
	created = true
	session, err := f.service.Projects.Instances.Databases.Sessions.Create(f.database, &api.CreateSessionRequest{}).Context(ctx).Do()
	if err != nil {
		t.Fatal("create independent CLI observer")
	}
	f.session = session.Name
	return f
}

type spannerCLITransport func(*http.Request) (*http.Response, error)

func (fn spannerCLITransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func (f *spannerCLIFixture) env() map[string]string {
	return map[string]string{"GOMIGRATE_DRIVER": "spanner", "GOMIGRATE_DSN": "spanner://" + f.database, "GOMIGRATE_DIR": "migrations", "GOMIGRATE_SPANNER_EMULATOR_REST_ENDPOINT": f.endpoint}
}
func (f *spannerCLIFixture) query(t *testing.T, sql string) [][]any {
	t.Helper()
	result, err := f.service.Projects.Instances.Databases.Sessions.ExecuteSql(f.session, &api.ExecuteSqlRequest{Sql: sql, Transaction: &api.TransactionSelector{SingleUse: &api.TransactionOptions{ReadOnly: &api.ReadOnly{Strong: true}}}}).Context(f.ctx).Do()
	if err != nil {
		t.Fatal("independent CLI observer query failed")
	}
	return result.Rows
}
func (f *spannerCLIFixture) history(t *testing.T, generation string) string {
	t.Helper()
	rows := f.query(t, "SELECT Epoch, Generation, Payload FROM GoMigrateControl WHERE Slot='state' LIMIT 2")
	if len(rows) != 1 || len(rows[0]) != 3 || rows[0][1] != generation {
		t.Fatal("native CLI journal generation differs")
	}
	epoch, ok := rows[0][0].(string)
	if !ok || len(epoch) != 32 {
		t.Fatal("native CLI epoch missing")
	}
	payload, ok := rows[0][2].(string)
	if !ok || !json.Valid([]byte(payload)) {
		t.Fatal("native CLI history payload invalid")
	}
	return payload
}
func (f *spannerCLIFixture) table(t *testing.T, name string) string {
	t.Helper()
	ddl, err := f.service.Projects.Instances.Databases.GetDdl(f.database).Context(f.ctx).Do()
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range ddl.Statements {
		if strings.HasPrefix(sql, "CREATE TABLE "+name+" (") || strings.HasPrefix(sql, "CREATE TABLE `"+name+"` (") {
			return sql
		}
	}
	return ""
}

func (f *spannerCLIFixture) submitted(t *testing.T, plan spannerCLIPlan) {
	t.Helper()
	operation, err := f.service.Projects.Instances.Databases.Operations.Get(f.database + "/operations/gomigrate_" + plan.ID).Context(f.ctx).Do()
	var metadata struct {
		Statements []string `json:"statements"`
	}
	if err != nil || operation == nil || !operation.Done || operation.Error != nil || json.Unmarshal(operation.Metadata, &metadata) != nil || len(metadata.Statements) != 1 || metadata.Statements[0] != plan.SQL {
		t.Fatal("reviewed CLI/MCP SQL differs from the actual successful native operation")
	}
}

func spannerCLISource(t *testing.T, names ...string) {
	t.Helper()
	dir := t.TempDir()
	t.Logf("project=go-migrate owner=%s source=%s; lifetime=test; cleanup=testing removes exclusive source", t.Name(), dir)
	t.Chdir(dir)
	if err := os.Mkdir("migrations", 0o700); err != nil {
		t.Fatal(err)
	}
	spannerCLIFiles(t, names...)
}
func spannerCLIFiles(t *testing.T, names ...string) {
	t.Helper()
	for i, name := range names {
		stem := strconv.Itoa(i + 1)
		write(t, "migrations/"+stem+"_events.up.sql", "CREATE TABLE `"+name+"` (`Id` INT64 NOT NULL, `Value` STRING(MAX)) PRIMARY KEY (`Id` ASC)")
		write(t, "migrations/"+stem+"_events.down.sql", "DROP TABLE `"+name+"`")
	}
}
func spannerCLIRun(t *testing.T, env map[string]string, args ...string) (testEnvelope, int) {
	t.Helper()
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "native-Spanner-fixture", slices.Concat([]string{"-o", "json", "--dir", "migrations"}, args), &out, &stderr, envFunc(env))
	return decode(t, out.String()), code
}
func spannerCLISuccess(t *testing.T, env map[string]string, args ...string) testEnvelope {
	t.Helper()
	e, code := spannerCLIRun(t, env, args...)
	if code != ExitOK || !e.OK {
		t.Fatalf("native Spanner CLI %s failed exit=%d error=%+v", args[0], code, e.Error)
	}
	return e
}

type spannerCLIPlan struct{ ID, SQL, Mode, Warning string }

func spannerCLIReadPlan(t *testing.T, e testEnvelope) spannerCLIPlan {
	t.Helper()
	var data struct {
		ID         string `json:"plan_id"`
		Mode       string `json:"ownership_mode"`
		Warning    string `json:"warning"`
		Migrations []struct {
			Statements []string `json:"statements"`
		} `json:"migrations"`
	}
	if json.Unmarshal(e.Data, &data) != nil || len(data.ID) != 64 || len(data.Migrations) != 1 || len(data.Migrations[0].Statements) != 1 || data.Mode == "" || data.Warning == "" {
		t.Fatal("Spanner preview omitted exact SQL, mode, warning or approval")
	}
	return spannerCLIPlan{data.ID, data.Migrations[0].Statements[0], data.Mode, data.Warning}
}

const spannerMCPChild = "GOMIGRATE_TEST_SPANNER_MCP_CHILD"

func TestSpannerNativeMCPChild(t *testing.T) {
	if os.Getenv(spannerMCPChild) != "1" {
		return
	}
	i := slices.Index(os.Args, "--")
	if i < 0 {
		t.Fatal("missing owned stdio args")
	}
	os.Exit(Run(t.Context(), "native-Spanner-MCP", os.Args[i+1:], os.Stdout, os.Stderr, os.LookupEnv))
}

func spannerCLIMCP(t *testing.T, env map[string]string, preserve bool, grants ...string) *mcp.ClientSession {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 2*time.Minute)
	t.Cleanup(cancel)
	args := []string{"-test.run=^TestSpannerNativeMCPChild$", "--", "--driver", "spanner", "--dsn", env["GOMIGRATE_DSN"], "--dir", "migrations"}
	if preserve {
		args = append(args, "--preserve-ddl")
	}
	args = append(args, "mcp")
	args = append(args, grants...)
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = append(cmd.Environ(), spannerMCPChild+"=1", "GOMIGRATE_SPANNER_EMULATOR_REST_ENDPOINT="+env["GOMIGRATE_SPANNER_EMULATOR_REST_ENDPOINT"])
	cmd.Stderr = os.Stderr
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "native-Spanner-operator"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal("connect actual Spanner stdio process")
	}
	t.Logf("project=go-migrate owner=%s stdio_pid=%d started=%s; lifetime=test; cleanup=close client stdin and wait", t.Name(), cmd.Process.Pid, time.Now().UTC().Format(time.RFC3339Nano))
	t.Cleanup(func() {
		if err := cs.Close(); err != nil {
			t.Error("close owned Spanner stdio client")
		}
		if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
			t.Error("owned Spanner stdio child did not exit")
		} else {
			t.Logf("owned Spanner stdio pid=%d exit=%d", cmd.Process.Pid, cmd.ProcessState.ExitCode())
		}
	})
	return cs
}

func spannerCLIMCPPreview(t *testing.T, client *mcp.ClientSession, tool string, args map[string]any, want spannerCLIPlan) {
	t.Helper()
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if got := spannerCLIReadPlan(t, decode(t, string(raw))); got != want {
		t.Fatal("CLI and MCP structured approval differ")
	}
	texts := 0
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			texts++
			if got := spannerCLIReadPlan(t, decode(t, text.Text)); got != want {
				t.Fatal("MCP portable text lost SQL/mode/warning")
			}
		}
	}
	if texts == 0 {
		t.Fatal("MCP omitted portable preview text")
	}
}

func TestSpannerNativeCLIWorkflow(t *testing.T) {
	f := spannerCLINativeFixture(t)
	name := "CLISpanner" + f.suffix
	spannerCLISource(t, name)
	env := f.env()
	if e, code := spannerCLIRun(t, env, "up", "--dry-run"); code != ExitError || e.Error == nil || f.table(t, "GoMigrateControl") != "" {
		t.Fatal("read-only Spanner preview initialized protected state")
	}
	spannerCLISuccess(t, env, "--dir", "missing-source", "bootstrap")
	before := f.history(t, "0")
	plan := spannerCLIReadPlan(t, spannerCLISuccess(t, env, "up", "--dry-run"))
	again := spannerCLIReadPlan(t, spannerCLISuccess(t, env, "up", "--dry-run"))
	if plan != again || plan.Mode != "marked" || !strings.Contains(plan.SQL, "gm_own_") || f.history(t, "0") != before {
		t.Fatal("marked preview/warning changed state or omitted marker")
	}
	for _, previewArgs := range [][]string{{"up", "--sql"}, {"up", "--dry-run"}} {
		var stdout, stderr bytes.Buffer
		code := Run(t.Context(), "native-Spanner-fixture", slices.Concat([]string{"--dir", "migrations"}, previewArgs), &stdout, &stderr, envFunc(env))
		if code != ExitOK || !strings.Contains(stdout.String(), "    "+plan.SQL+"\n") || strings.Contains(stdout.String(), plan.SQL+";") || !strings.Contains(stdout.String(), plan.Warning) || !strings.Contains(stdout.String(), "Ownership mode: marked") {
			t.Fatal("plain/--sql preview changed submitted SQL or lost visible mode warning")
		}
	}
	if e, code := spannerCLIRun(t, env, "up"); code != ExitError || e.Error == nil || f.history(t, "0") != before {
		t.Fatal("unapproved CLI changed native history")
	}
	spannerCLISuccess(t, env, "up", "--expect-plan", plan.ID)
	f.submitted(t, plan)
	if !strings.Contains(f.table(t, name), "gm_own_") {
		t.Fatal("approved CLI did not create marked table")
	}
	f.history(t, "2")
	spannerCLISuccess(t, env, "status")
	spannerCLISuccess(t, env, "validate")
	spannerCLISuccess(t, env, "--dir", "missing-source", "inspect-claim")
	spannerCLISuccess(t, env, "--dir", "missing-source", "resume")
	if e, code := spannerCLIRun(t, env, "up", "--expect-plan", plan.ID); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" {
		t.Fatal("CLI reused stale native approval")
	}
	down := spannerCLIReadPlan(t, spannerCLISuccess(t, env, "down", "--dry-run"))
	spannerCLISuccess(t, env, "down", "--expect-plan", down.ID)
	f.submitted(t, down)
	if f.table(t, name) != "" {
		t.Fatal("approved CLI Down left actual table")
	}
	f.history(t, "4")
}

func TestSpannerNativeCLIPreservedBoundary(t *testing.T) {
	f := spannerCLINativeFixture(t)
	first, second := "CLISpannerPreserved"+f.suffix, "CLISpannerMarked"+f.suffix
	spannerCLISource(t, first)
	env := f.env()
	spannerCLISuccess(t, env, "--dir", "missing-source", "bootstrap")
	marked := spannerCLIReadPlan(t, spannerCLISuccess(t, env, "up", "--dry-run"))
	preserved := spannerCLIReadPlan(t, spannerCLISuccess(t, env, "--preserve-ddl", "up", "--dry-run"))
	if preserved.Mode != "preserve-ddl" || strings.Contains(preserved.SQL, "gm_own_") || preserved.ID == marked.ID || !strings.Contains(strings.ToLower(preserved.Warning), "rollback") {
		t.Fatal("preserve-DDL preview hid its irreversible policy")
	}
	if e, code := spannerCLIRun(t, env, "up", "--expect-plan", preserved.ID); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" {
		t.Fatal("cross-mode CLI approval accepted")
	}
	spannerCLISuccess(t, env, "--preserve-ddl", "up", "--expect-plan", preserved.ID)
	f.submitted(t, preserved)
	f.history(t, "2")
	if strings.Contains(f.table(t, first), "gm_own_") {
		t.Fatal("preserved CLI source acquired hidden marker")
	}
	spannerCLIFiles(t, first, second)
	up := spannerCLIReadPlan(t, spannerCLISuccess(t, env, "up", "--dry-run"))
	spannerCLISuccess(t, env, "up", "--expect-plan", up.ID)
	down := spannerCLIReadPlan(t, spannerCLISuccess(t, env, "down", "--dry-run"))
	spannerCLISuccess(t, env, "down", "--expect-plan", down.ID)
	f.history(t, "6")
	if e, code := spannerCLIRun(t, env, "down", "--dry-run"); code != ExitError || e.Error == nil || e.Error.Code != "irreversible" {
		t.Fatalf("marked CLI reinterpreted preserved history: %+v", e.Error)
	}
	if f.table(t, first) == "" || f.table(t, second) != "" {
		t.Fatal("mixed-mode CLI crossed preserved rollback boundary")
	}
}

func TestSpannerNativeMCPStdioOperatorGrants(t *testing.T) {
	a, b := spannerCLINativeFixture(t), spannerCLINativeFixture(t)
	name := "CLISpannerMCP" + a.suffix
	spannerCLISource(t, name)
	ea, eb := a.env(), b.env()
	for _, env := range []map[string]string{ea, eb} {
		spannerCLISuccess(t, env, "--dir", "missing-source", "bootstrap")
	}
	up := spannerCLIReadPlan(t, spannerCLISuccess(t, ea, "up", "--dry-run"))
	preview := spannerCLIMCP(t, ea, false)
	neoCLINoOperatorTools(t, preview)
	spannerCLIMCPPreview(t, preview, "plan", nil, up)
	spannerCLIMCPPreview(t, preview, "apply", nil, up)
	nativeCHApprovalError(t, preview, "apply", approvalArgs(up.ID), "operator_approval_required")
	self := approvalArgs(up.ID)
	self["approve_apply"] = up.ID
	if e, failed, _ := nativeCHCall(t, preview, "apply", self); !failed || e.OK {
		t.Fatal("MCP client granted itself native execution")
	}
	cross := spannerCLIMCP(t, eb, false, "--approve-apply", up.ID)
	nativeCHApprovalError(t, cross, "apply", approvalArgs(up.ID), "plan_changed")
	nativeCHApprovalError(t, cross, "apply", approvalArgs(up.ID), "operator_approval_required")
	mode := spannerCLIMCP(t, ea, true, "--approve-apply", up.ID)
	nativeCHApprovalError(t, mode, "apply", approvalArgs(up.ID), "plan_changed")
	nativeCHApprovalError(t, mode, "apply", approvalArgs(up.ID), "operator_approval_required")
	a.history(t, "0")
	b.history(t, "0")
	approved := spannerCLIMCP(t, ea, false, "--approve-apply", up.ID)
	spannerCLIMCPPreview(t, approved, "apply", nil, up)
	if e, failed, _ := nativeCHCall(t, approved, "apply", approvalArgs(up.ID)); failed || !e.OK {
		t.Fatalf("operator-granted Spanner stdio apply failed: %+v", e.Error)
	}
	a.submitted(t, up)
	nativeCHApprovalError(t, approved, "apply", approvalArgs(up.ID), "operator_approval_required")
	a.history(t, "2")
	if !strings.Contains(a.table(t, name), "gm_own_") {
		t.Fatal("real stdio operator did not install marked table")
	}
	for _, tool := range []string{"status", "validate"} {
		if e, failed, _ := nativeCHCall(t, preview, tool, nil); failed || !e.OK {
			t.Fatal("stdio native readback failed")
		}
	}
	bup := spannerCLIReadPlan(t, spannerCLISuccess(t, eb, "up", "--dry-run"))
	spannerCLISuccess(t, eb, "up", "--expect-plan", bup.ID)
	down := spannerCLIReadPlan(t, spannerCLISuccess(t, ea, "down", "--dry-run"))
	spannerCLIMCPPreview(t, preview, "rollback", map[string]any{"steps": 1}, down)
	nativeCHApprovalError(t, preview, "rollback", approvalArgs(down.ID), "operator_approval_required")
	nativeCHApprovalError(t, spannerCLIMCP(t, eb, false, "--approve-rollback", down.ID), "rollback", approvalArgs(down.ID), "plan_changed")
	b.history(t, "2")
	rollback := spannerCLIMCP(t, ea, false, "--approve-rollback", down.ID)
	if e, failed, _ := nativeCHCall(t, rollback, "rollback", approvalArgs(down.ID)); failed || !e.OK {
		t.Fatalf("operator-granted stdio rollback failed: %+v", e.Error)
	}
	a.submitted(t, down)
	nativeCHApprovalError(t, rollback, "rollback", approvalArgs(down.ID), "operator_approval_required")
	a.history(t, "4")
	if a.table(t, name) != "" || b.table(t, name) == "" {
		t.Fatal("stdio grant crossed native target")
	}
}

func TestSpannerNativeCLISourceFreeLostReplyRecovery(t *testing.T) {
	f := spannerCLINativeFixture(t)
	name := "CLISpannerRecovery" + f.suffix
	spannerCLISource(t, name)
	upstream, _ := url.Parse(f.endpoint)
	var lose atomic.Bool
	var attempts atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		withinDatabase := r.URL.Path == "/v1/"+f.database || strings.HasPrefix(r.URL.Path, "/v1/"+f.database+"/")
		if r.Header.Get("Authorization") != "" || !withinDatabase {
			http.Error(w, "owned proxy refused another resource", http.StatusForbidden)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read owned request", 500)
			return
		}
		_ = r.Body.Close()
		application := false
		if r.Method == http.MethodPatch && r.URL.Path == "/v1/"+f.database+"/ddl" {
			var body api.UpdateDatabaseDdlRequest
			if json.Unmarshal(raw, &body) != nil {
				http.Error(w, "decode owned DDL", 500)
				return
			}
			for _, sql := range body.Statements {
				if strings.Contains(sql, name) {
					application = true
				}
			}
			if application {
				attempts.Add(1)
			}
		}
		request := r.Clone(r.Context())
		request.RequestURI = ""
		request.URL.Scheme, request.URL.Host = upstream.Scheme, upstream.Host
		request.Host = upstream.Host
		request.Body = io.NopCloser(bytes.NewReader(raw))
		response, err := f.transport.RoundTrip(request)
		if err != nil {
			http.Error(w, "owned upstream failed", 500)
			return
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil {
			http.Error(w, "owned upstream body failed", 500)
			return
		}
		if application && lose.CompareAndSwap(true, false) {
			var op api.Operation
			if response.StatusCode != 200 || json.Unmarshal(body, &op) != nil || !op.Done || op.Error != nil {
				http.Error(w, "owned application did not complete", 500)
				return
			}
			conn, _, e := w.(http.Hijacker).Hijack()
			if e == nil {
				_ = conn.Close()
			}
			return
		}
		for key, values := range response.Header {
			w.Header()[key] = slices.Clone(values)
		}
		w.WriteHeader(response.StatusCode)
		_, _ = w.Write(body)
	}))
	t.Logf("project=go-migrate owner=%s exclusive reply-loss proxy=%s; lifetime=test; cleanup=close/join server after CLI calls", t.Name(), proxy.URL)
	t.Cleanup(proxy.Close)
	env := f.env()
	env["GOMIGRATE_SPANNER_EMULATOR_REST_ENDPOINT"] = proxy.URL
	spannerCLISuccess(t, env, "--dir", "missing-source", "bootstrap")
	plan := spannerCLIReadPlan(t, spannerCLISuccess(t, env, "up", "--dry-run"))
	lose.Store(true)
	e, code := spannerCLIRun(t, env, "up", "--expect-plan", plan.ID)
	if code != ExitError || e.Error == nil || !slices.Contains(e.Error.Codes, "commit_outcome_unknown") || lose.Load() || attempts.Load() != 1 {
		t.Fatalf("CLI did not quarantine one lost successful PATCH: %+v", e.Error)
	}
	if f.table(t, name) == "" {
		t.Fatal("upstream successful CREATE was not observed")
	}
	f.history(t, "1")
	claim := spannerCLISuccess(t, env, "--dir", "missing-source", "inspect-claim")
	if !bytes.Contains(claim.Data, []byte(plan.ID)) {
		t.Fatal("source-free CLI lost durable claim")
	}
	spannerCLISuccess(t, env, "--dir", "missing-source", "resume")
	f.submitted(t, plan)
	f.history(t, "2")
	if attempts.Load() != 1 {
		t.Fatal("source-free CLI recovery resubmitted application DDL")
	}
	down := spannerCLIReadPlan(t, spannerCLISuccess(t, env, "down", "--dry-run"))
	spannerCLISuccess(t, env, "down", "--expect-plan", down.ID)
	f.history(t, "4")
	if f.table(t, name) != "" || attempts.Load() != 2 {
		t.Fatal("CLI recovery roundtrip changed dispatch count")
	}
}
