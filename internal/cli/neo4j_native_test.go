// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
	native "github.com/go-gen-ecosystem/go-migrate/neo4j"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type neoCLIFixture struct {
	client                                *http.Client
	httpURL, user, password, index, label string
	env                                   map[string]string
}

func (f neoCLIFixture) query(t *testing.T, statement string, parameters map[string]any) []map[string]json.RawMessage {
	t.Helper()
	// Cleanup must remain usable after testing cancels the test context.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 15*time.Second)
	defer cancel()
	if parameters == nil {
		parameters = map[string]any{}
	}
	body, err := json.Marshal(map[string]any{"statements": []any{map[string]any{"statement": statement, "parameters": parameters}}})
	if err != nil {
		t.Fatal("encode independent fixture query failed")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.httpURL, bytes.NewReader(body))
	if err != nil {
		t.Fatal("build independent fixture query failed")
	}
	req.SetBasicAuth(f.user, f.password)
	req.Header.Set("Content-Type", "application/json")
	res, err := f.client.Do(req)
	if err != nil {
		t.Fatal("independent local Neo4j fixture query failed")
	}
	defer func() {
		if err := res.Body.Close(); err != nil {
			t.Error("close local fixture response failed")
		}
	}()
	var result struct {
		Results []struct {
			Columns []string
			Data    []struct{ Row []json.RawMessage }
		}
		Errors []struct{ Code string }
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&result) != nil || len(result.Errors) != 0 || len(result.Results) != 1 {
		t.Fatal("independent local Neo4j fixture rejected query")
	}
	rows := make([]map[string]json.RawMessage, 0, len(result.Results[0].Data))
	for _, data := range result.Results[0].Data {
		if len(data.Row) != len(result.Results[0].Columns) {
			t.Fatal("independent fixture column mismatch")
		}
		row := make(map[string]json.RawMessage, len(data.Row))
		for i, col := range result.Results[0].Columns {
			row[col] = data.Row[i]
		}
		rows = append(rows, row)
	}
	return rows
}

func neoCLIString(t *testing.T, row map[string]json.RawMessage, name string) string {
	t.Helper()
	var value string
	if json.Unmarshal(row[name], &value) != nil {
		t.Fatal("independent fixture expected string metadata")
	}
	return value
}

func neoCLIFixtureOpen(t *testing.T) neoCLIFixture {
	t.Helper()
	httpAddress, boltAddress := os.Getenv("GOMIGRATE_TEST_NEO4J_HTTP"), os.Getenv("GOMIGRATE_TEST_NEO4J_BOLT")
	if httpAddress == "" && boltAddress == "" {
		t.Skip("owned local Neo4j fixture not configured")
	}
	if os.Getenv("GOMIGRATE_TEST_NEO4J_DISPOSABLE") != "1" {
		t.Fatal("explicit disposable Neo4j fixture opt-in required")
	}
	h, err := url.Parse(httpAddress)
	if err != nil || h.Scheme != "http" || h.User != nil || h.RawQuery != "" || h.Fragment != "" || h.Path != "" && h.Path != "/" || !nativeCHLoopback(h.Host) {
		t.Fatal("fixture requires explicit loopback HTTP endpoint")
	}
	b, err := url.Parse(boltAddress)
	if err != nil || b.Scheme != "bolt" || b.User != nil || b.Path != "" || b.RawQuery != "" || b.Fragment != "" || !nativeCHLoopback(b.Host) {
		t.Fatal("fixture requires explicit direct loopback Bolt endpoint")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	release, err := testfixture.AcquireNeo4j(ctx, httpAddress)
	cancel()
	if err != nil {
		t.Fatal("exclusive local Neo4j fixture acquisition failed")
	}
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Error("exclusive local Neo4j fixture release failed")
		}
	})
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != h.Host {
			return nil, errors.New("fixture refuses unexpected destination")
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, address)
	}}
	f := neoCLIFixture{client: &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, user: os.Getenv("GOMIGRATE_TEST_NEO4J_USER"), password: os.Getenv("GOMIGRATE_TEST_NEO4J_PASSWORD")}
	t.Cleanup(f.client.CloseIdleConnections)
	if f.user == "" || f.password == "" {
		t.Fatal("fixture credentials must be explicit")
	}
	h.Path = "/db/neo4j/tx/commit"
	f.httpURL = h.String()
	b.User = url.UserPassword(f.user, f.password)
	b.Path = "/neo4j"
	f.env = map[string]string{"GOMIGRATE_DRIVER": "neo4j", "GOMIGRATE_DSN": b.String(), "GOMIGRATE_DIR": "migrations"}
	rows := f.query(t, "CALL dbms.components() YIELD versions,edition RETURN versions,edition", nil)
	var versions []string
	if len(rows) != 1 || json.Unmarshal(rows[0]["versions"], &versions) != nil || len(versions) == 0 || !strings.HasPrefix(versions[0], "5.26.") || neoCLIString(t, rows[0], "edition") != "community" {
		t.Fatal("fixture requires registered Neo4j Community 5.26.x")
	}
	if len(f.query(t, "SHOW INDEXES YIELD name WHERE name STARTS WITH 'gomigrate_' RETURN name", nil)) != 0 || len(f.query(t, "SHOW CONSTRAINTS YIELD name WHERE name STARTS WITH 'gomigrate_' RETURN name", nil)) != 0 || len(f.query(t, "MATCH(n:GoMigrateControl) RETURN elementId(n) AS id", nil)) != 0 {
		t.Fatal("protected namespace preexists; refusing mutation")
	}
	salt := nativeCHToken(t)
	f.index = "gmcli_range_" + salt
	f.label = "GMCLIPerson_" + salt
	t.Logf("owner=%s; run=Neo4j CLI/MCP; owned index=%s label=%s; protected namespace absent; cleanup=only new protected objects and exact application index", t.Name(), f.index, f.label)
	t.Cleanup(func() {
		for _, row := range f.query(t, "SHOW CONSTRAINTS YIELD name WHERE name STARTS WITH 'gomigrate_' OR name=$name RETURN name", map[string]any{"name": f.index}) {
			name := neoCLIString(t, row, "name")
			f.query(t, "DROP CONSTRAINT `"+name+"`", nil)
		}
		for _, row := range f.query(t, "SHOW INDEXES YIELD name WHERE name STARTS WITH 'gomigrate_' OR name=$name RETURN name", map[string]any{"name": f.index}) {
			name := neoCLIString(t, row, "name")
			f.query(t, "DROP INDEX `"+name+"`", nil)
		}
		f.query(t, "MATCH(n:GoMigrateControl) DELETE n", nil)
		if len(f.query(t, "SHOW INDEXES YIELD name WHERE name STARTS WITH 'gomigrate_' OR name=$name RETURN name", map[string]any{"name": f.index})) != 0 || len(f.query(t, "SHOW CONSTRAINTS YIELD name WHERE name STARTS WITH 'gomigrate_' OR name=$name RETURN name", map[string]any{"name": f.index})) != 0 || len(f.query(t, "MATCH(n:GoMigrateControl) RETURN n", nil)) != 0 {
			t.Error("owned Neo4j CLI cleanup unconfirmed")
		}
	})
	return f
}

func neoCLIFiles(t *testing.T, f neoCLIFixture) (string, string) {
	t.Helper()
	up := "CREATE RANGE INDEX `" + f.index + "` FOR (n:`" + f.label + "`) ON (n.`lastName`, n.`firstName`)"
	down := "DROP INDEX `" + f.index + "`"
	if err := os.Mkdir("migrations", 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/001_person.up.cypher", up)
	write(t, "migrations/001_person.down.cypher", down)
	catalog, err := native.ParseCatalog(fstest.MapFS{"001_person.up.cypher": {Data: []byte(up)}, "001_person.down.cypher": {Data: []byte(down)}})
	if err != nil {
		t.Fatal("parse real CLI fixture catalog failed")
	}
	u, err := catalog.Statement("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	d, err := catalog.Statement("1", migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	return u.Cypher, d.Cypher
}

func neoCLIRun(t *testing.T, f neoCLIFixture, args ...string) (testEnvelope, int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var out, stderr bytes.Buffer
	code := Run(ctx, "native-fixture", slices.Concat([]string{"-o", "json", "--dir", "migrations"}, args), &out, &stderr, envFunc(f.env))
	raw := out.String() + stderr.String()
	for _, secret := range []string{f.password, url.QueryEscape(f.password), f.user + ":"} {
		if secret != "" && strings.Contains(raw, secret) {
			t.Fatal("native CLI leaked fixture credentials")
		}
	}
	return decode(t, out.String()), code, raw
}

func neoCLISuccess(t *testing.T, f neoCLIFixture, args ...string) testEnvelope {
	t.Helper()
	e, code, _ := neoCLIRun(t, f, args...)
	if code != ExitOK || !e.OK {
		t.Fatalf("Neo4j CLI %s failed: exit=%d error=%+v", args[0], code, e.Error)
	}
	return e
}

func neoCLIPreview(t *testing.T, e testEnvelope, cypher string) string {
	t.Helper()
	var data struct {
		PlanID     string `json:"plan_id"`
		Migrations []struct {
			Statements []string `json:"statements"`
		} `json:"migrations"`
	}
	if json.Unmarshal(e.Data, &data) != nil || len(data.PlanID) != 64 || len(data.Migrations) != 1 || !slices.Equal(data.Migrations[0].Statements, []string{cypher}) {
		t.Fatal("native preview lost exact canonical Cypher or approval identity")
	}
	return data.PlanID
}

func (f neoCLIFixture) app(t *testing.T, want bool) {
	t.Helper()
	rows := f.query(t, "SHOW INDEXES YIELD name,type,labelsOrTypes,properties WHERE name=$name RETURN name,type,labelsOrTypes,properties", map[string]any{"name": f.index})
	if !want {
		if len(rows) != 0 {
			t.Fatal("unexpected application schema mutation")
		}
		return
	}
	var labels, properties []string
	if len(rows) != 1 || neoCLIString(t, rows[0], "type") != "RANGE" || json.Unmarshal(rows[0]["labelsOrTypes"], &labels) != nil || json.Unmarshal(rows[0]["properties"], &properties) != nil || !slices.Equal(labels, []string{f.label}) || !slices.Equal(properties, []string{"lastName", "firstName"}) {
		t.Fatal("application index differs from approved ordered Cypher")
	}
}

func (f neoCLIFixture) journal(t *testing.T, count int) [32]byte {
	t.Helper()
	rows := f.query(t, "MATCH(n:GoMigrateControl {key:'history'}) RETURN n.payload AS payload,n.events AS events", nil)
	var n int
	if len(rows) != 1 || json.Unmarshal(rows[0]["events"], &n) != nil || n != count {
		t.Fatal("independent native journal event count differs")
	}
	return sha256.Sum256([]byte(neoCLIString(t, rows[0], "payload")))
}

func neoCLINoOperatorTools(t *testing.T, cs *mcp.ClientSession) {
	t.Helper()
	nativeCHNoOperatorTools(t, cs)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if strings.Contains(strings.ToLower(tool.Name), "cancel") {
			t.Fatal("MCP exposed operator-only cancellation")
		}
	}
}

func neoCLIMCPPreview(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, cypher string) string {
	t.Helper()
	e, failed, result := nativeCHCall(t, cs, tool, args)
	if tool == "plan" {
		if failed || !e.OK {
			t.Fatalf("Neo4j MCP plan failed: %+v", e.Error)
		}
	} else if !failed || e.Error == nil || e.Error.Code != "confirmation_required" {
		t.Fatal("MCP omitted pre-confirmation preview")
	}
	id := neoCLIPreview(t, e, cypher)
	texts := 0
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			texts++
			if neoCLIPreview(t, decode(t, text.Text), cypher) != id {
				t.Fatal("MCP text preview identity differs")
			}
		}
	}
	if texts == 0 {
		t.Fatal("MCP omitted portable serialized Cypher preview")
	}
	return id
}

func TestNeo4jNativeMCPRejectsSelfApprovalBeforeOpeningTarget(t *testing.T) {
	env := map[string]string{"GOMIGRATE_DRIVER": "neo4j", "GOMIGRATE_DSN": "bolt://fixture-user:fixture-secret@127.0.0.1:bad-port/private-db", "GOMIGRATE_DIR": "absent-fixture-source"}
	cs := connectMCP(t, mcpGlobals(env))
	neoCLINoOperatorTools(t, cs)
	for _, tool := range []string{"apply", "rollback"} {
		e, failed, res := nativeCHCall(t, cs, tool, approvalArgs(strings.Repeat("a", 64)))
		if !failed || e.Error == nil || e.Error.Code != "operator_approval_required" {
			t.Fatal("self-confirmation reached invalid native target")
		}
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"fixture-user", "fixture-secret", "private-db", "bad-port", "absent-fixture-source"} {
			if strings.Contains(string(raw), secret) {
				t.Fatal("self-approval rejection leaked fixture details")
			}
		}
	}
}

func TestNeo4jNativeCLIWorkflow(t *testing.T) {
	f := neoCLIFixtureOpen(t)
	t.Chdir(t.TempDir())
	up, down := neoCLIFiles(t, f)
	if e, code, _ := neoCLIRun(t, f, "up", "--dry-run"); code != ExitError || e.Error == nil || e.Error.Code != "approval_target_unavailable" {
		t.Fatal("read-only native prediction bootstrapped protected state")
	}
	f.app(t, false)
	if len(f.query(t, "MATCH(n:GoMigrateControl) RETURN n", nil)) != 0 || len(f.query(t, "SHOW INDEXES YIELD name WHERE name STARTS WITH 'gomigrate_' RETURN name", nil)) != 0 || len(f.query(t, "SHOW CONSTRAINTS YIELD name WHERE name STARTS WITH 'gomigrate_' RETURN name", nil)) != 0 {
		t.Fatal("prediction wrote native control metadata")
	}
	missing := "missing-native-source"
	neoCLISuccess(t, f, "--dir", missing, "bootstrap")
	before := f.journal(t, 0)
	id := neoCLIPreview(t, neoCLISuccess(t, f, "up", "--dry-run"), up)
	if neoCLIPreview(t, neoCLISuccess(t, f, "up", "--dry-run"), up) != id || f.journal(t, 0) != before {
		t.Fatal("native prediction changed state or approval")
	}
	var out, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	code := Run(ctx, "native-fixture", []string{"--dir", "migrations", "up", "--sql"}, &out, &stderr, envFunc(f.env))
	cancel()
	if code != ExitOK || !strings.Contains(out.String(), up) {
		t.Fatal("native --sql omitted exact approved Cypher")
	}
	if e, code, _ := neoCLIRun(t, f, "up"); code != ExitError || e.Error == nil {
		t.Fatal("native CLI accepted missing approval")
	}
	f.app(t, false)
	neoCLISuccess(t, f, "up", "--expect-plan", id)
	f.app(t, true)
	before = f.journal(t, 2)
	status := neoCLISuccess(t, f, "status")
	var state struct {
		Current string `json:"current"`
		Dirty   bool   `json:"dirty"`
	}
	if json.Unmarshal(status.Data, &state) != nil || state.Current != "1" || state.Dirty {
		t.Fatal("native status did not read committed clean history")
	}
	neoCLISuccess(t, f, "validate")
	neoCLISuccess(t, f, "--dir", missing, "inspect-claim")
	neoCLISuccess(t, f, "--dir", missing, "resume")
	if e, code, _ := neoCLIRun(t, f, "--dir", missing, "cancel-claim", "--token", strings.Repeat("0", 32)); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" {
		t.Fatal("source-free operator cancellation accepted unknown token")
	}
	if f.journal(t, 2) != before {
		t.Fatal("clean source-free recovery changed journal")
	}
	if e, code, _ := neoCLIRun(t, f, "up", "--expect-plan", id); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" {
		t.Fatal("CLI accepted stale native approval")
	}
	downID := neoCLIPreview(t, neoCLISuccess(t, f, "down", "--dry-run"), down)
	neoCLISuccess(t, f, "down", "--expect-plan", downID)
	f.app(t, false)
	f.journal(t, 4)
}

func TestNeo4jNativeCLIDirtyClaimCancellationWithoutCatalog(t *testing.T) {
	f := neoCLIFixtureOpen(t)
	t.Chdir(t.TempDir())
	if err := os.Mkdir("migrations", 0o755); err != nil {
		t.Fatal(err)
	}
	up := "CREATE CONSTRAINT `" + f.index + "` FOR (n:`" + f.label + "`) REQUIRE (n.`id`) IS UNIQUE"
	write(t, "migrations/001_unique.up.cypher", up)
	write(t, "migrations/001_unique.down.cypher", "DROP CONSTRAINT `"+f.index+"`")
	ids := make([]string, 0, 2)
	t.Logf("owned duplicate nodes: label=%s; value=fixture-duplicate; cleanup=exact returned element IDs", f.label)
	t.Cleanup(func() {
		if len(ids) == 0 {
			return
		}
		f.query(t, "MATCH(n:`"+f.label+"`) WHERE elementId(n) IN $ids AND n.id=$value DELETE n", map[string]any{"ids": ids, "value": "fixture-duplicate"})
		if len(f.query(t, "MATCH(n) WHERE elementId(n) IN $ids RETURN n", map[string]any{"ids": ids})) != 0 {
			t.Error("owned duplicate-node cleanup unconfirmed")
		}
	})
	for _, row := range f.query(t, "CREATE (a:`"+f.label+"` {id:$value}), (b:`"+f.label+"` {id:$value}) RETURN elementId(a) AS a,elementId(b) AS b", map[string]any{"value": "fixture-duplicate"}) {
		ids = append(ids, neoCLIString(t, row, "a"), neoCLIString(t, row, "b"))
	}
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatal("owned duplicate fixture creation failed")
	}
	checkNodes := func() {
		t.Helper()
		rows := f.query(t, "MATCH(n:`"+f.label+"`) WHERE elementId(n) IN $ids RETURN elementId(n) AS id,n.id AS value", map[string]any{"ids": ids})
		if len(rows) != 2 {
			t.Fatal("operator recovery changed owned fixture nodes")
		}
		for _, row := range rows {
			if !slices.Contains(ids, neoCLIString(t, row, "id")) || neoCLIString(t, row, "value") != "fixture-duplicate" {
				t.Fatal("operator recovery changed fixture node identity or value")
			}
		}
	}
	missing := "known-missing-catalog"
	neoCLISuccess(t, f, "--dir", missing, "bootstrap")
	id := neoCLIPreview(t, neoCLISuccess(t, f, "up", "--dry-run"), up)
	failed, code, _ := neoCLIRun(t, f, "up", "--expect-plan", id)
	if code != ExitError || failed.OK || failed.Error == nil || failed.Error.Code != "dirty" {
		t.Fatal("real uniqueness failure did not retain primary dirty claim")
	}
	var failureData map[string]json.RawMessage
	if len(failed.Data) > 0 && !bytes.Equal(failed.Data, []byte("null")) {
		if json.Unmarshal(failed.Data, &failureData) != nil {
			t.Fatal("decode failed execution envelope")
		}
	}
	if _, exists := failureData["applied"]; exists {
		t.Fatal("failed native execution advertised applied migrations")
	}
	before := f.journal(t, 1)
	rows := f.query(t, "MATCH(n:GoMigrateControl {key:'history'}) RETURN n.payload AS payload", nil)
	var journal struct {
		Events []struct{ Kind, Token string }
	}
	if len(rows) != 1 || json.Unmarshal([]byte(neoCLIString(t, rows[0], "payload")), &journal) != nil || len(journal.Events) != 1 || journal.Events[0].Kind != "claim" {
		t.Fatal("independent failed journal has no original claim")
	}
	token := journal.Events[0].Token
	inspection := neoCLISuccess(t, f, "--dir", missing, "inspect-claim")
	var inspected struct {
		Dirty bool            `json:"dirty"`
		Claim *neo4jClaimJSON `json:"claim"`
	}
	if json.Unmarshal(inspection.Data, &inspected) != nil || !inspected.Dirty || inspected.Claim == nil || inspected.Claim.Token != token || inspected.Claim.Version != "1" || inspected.Claim.Direction != "up" || inspected.Claim.Statement.Cypher != up || inspected.Claim.Statement.Name != f.index || inspected.Claim.Statement.Label != f.label || !slices.Equal(inspected.Claim.Statement.Properties, []string{"id"}) || inspected.Claim.SchemaExists || inspected.Claim.Witness || inspected.Claim.Ready || !inspected.Claim.PredecessorExists {
		t.Fatal("source-free claim DTO lost exact failed statement or outcome evidence")
	}
	if e, code, _ := neoCLIRun(t, f, "--dir", missing, "resume"); code != ExitError || e.Error == nil || e.Error.Code != "dirty" {
		t.Fatal("source-free Resume certified failed uniqueness DDL")
	}
	if f.journal(t, 1) != before {
		t.Fatal("failed Resume changed durable claim")
	}
	checkNodes()
	neoCLISuccess(t, f, "--dir", missing, "cancel-claim", "--token", token)
	status := neoCLISuccess(t, f, "status")
	var state struct {
		Current string `json:"current"`
		Dirty   bool   `json:"dirty"`
		Pending int    `json:"pending"`
	}
	if json.Unmarshal(status.Data, &state) != nil || state.Current != "" || state.Dirty || state.Pending != 1 {
		t.Fatal("operator cancellation did not restore pending clean history")
	}
	f.journal(t, 2)
	checkNodes()
	if len(f.query(t, "SHOW CONSTRAINTS YIELD name WHERE name=$name RETURN name", map[string]any{"name": f.index})) != 0 || len(f.query(t, "SHOW INDEXES YIELD name WHERE name=$name RETURN name", map[string]any{"name": f.index})) != 0 {
		t.Fatal("failed/canceled uniqueness schema exists")
	}
	clean := neoCLISuccess(t, f, "--dir", missing, "inspect-claim")
	inspected.Claim = nil
	if json.Unmarshal(clean.Data, &inspected) != nil || inspected.Dirty || inspected.Claim != nil {
		t.Fatal("cancellation left a dirty CLI claim")
	}
	if fresh := neoCLIPreview(t, neoCLISuccess(t, f, "up", "--dry-run"), up); fresh == id {
		t.Fatal("cancellation preserved obsolete approval")
	}
}

// This registered pass-through route reaches the same physical database while
// giving approvals a different selected ingress. It never changes server state.
func neoCLIRoute(t *testing.T, target string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var clients []net.Conn
	var workers sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			s, err := net.DialTimeout("tcp", target, 5*time.Second)
			if err != nil {
				_ = c.Close()
				continue
			}
			mu.Lock()
			clients = append(clients, c, s)
			mu.Unlock()
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer func() { _ = c.Close(); _ = s.Close() }()
				finished := make(chan struct{})
				go func() { _, _ = io.Copy(s, c); _ = s.Close(); close(finished) }()
				_, _ = io.Copy(c, s)
				_ = c.Close()
				<-finished
			}()
		}
	}()
	t.Logf("owned pass-through Neo4j route=%s; owner=%s; pid=%d; termination=test cleanup", listener.Addr(), t.Name(), os.Getpid())
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
		mu.Lock()
		for _, c := range clients {
			_ = c.Close()
		}
		mu.Unlock()
		joined := make(chan struct{})
		go func() { workers.Wait(); close(joined) }()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("owned route clients did not terminate")
		}
	})
	return listener.Addr().String()
}

func TestNeo4jNativeMCPOperatorWorkflow(t *testing.T) {
	f := neoCLIFixtureOpen(t)
	t.Chdir(t.TempDir())
	up, down := neoCLIFiles(t, f)
	neoCLISuccess(t, f, "--dir", "missing-source", "bootstrap")
	ga := mcpGlobals(f.env)
	preview := connectMCP(t, ga)
	neoCLINoOperatorTools(t, preview)
	id := neoCLIMCPPreview(t, preview, "plan", nil, up)
	neoCLIMCPPreview(t, preview, "apply", nil, up)
	nativeCHApprovalError(t, preview, "apply", approvalArgs(id), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", id, false)), "apply", approvalArgs(id), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", id, false)), "apply", approvalArgs(strings.Repeat("b", 64)), "operator_approval_required")
	u, err := url.Parse(f.env["GOMIGRATE_DSN"])
	if err != nil {
		t.Fatal("parse fixture route failed")
	}
	u.Host = neoCLIRoute(t, u.Host)
	other := map[string]string{"GOMIGRATE_DRIVER": "neo4j", "GOMIGRATE_DSN": u.String(), "GOMIGRATE_DIR": "migrations"}
	gb := mcpGlobals(other)
	cross := connectMCP(t, gb, newMCPGrant("apply", id, false))
	nativeCHApprovalError(t, cross, "apply", approvalArgs(id), "plan_changed")
	nativeCHApprovalError(t, cross, "apply", approvalArgs(id), "operator_approval_required")
	f.app(t, false)
	f.journal(t, 0)
	otherID := neoCLIMCPPreview(t, connectMCP(t, gb), "plan", nil, up)
	if otherID == id {
		t.Fatal("approval omitted selected ingress route")
	}
	approved := connectMCP(t, ga, newMCPGrant("apply", id, false))
	neoCLIMCPPreview(t, approved, "apply", nil, up)
	if e, failed, _ := nativeCHCall(t, approved, "apply", approvalArgs(id)); failed || !e.OK {
		t.Fatalf("operator native apply failed: %+v", e.Error)
	}
	nativeCHApprovalError(t, approved, "apply", approvalArgs(id), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", id, false)), "apply", approvalArgs(id), "plan_changed")
	f.app(t, true)
	before := f.journal(t, 2)
	for _, tool := range []string{"status", "validate"} {
		if e, failed, _ := nativeCHCall(t, preview, tool, nil); failed || !e.OK {
			t.Fatal("native MCP readback failed")
		}
	}
	downID := neoCLIMCPPreview(t, preview, "plan", map[string]any{"direction": "down", "steps": 1}, down)
	neoCLIMCPPreview(t, preview, "rollback", map[string]any{"steps": 1}, down)
	nativeCHApprovalError(t, preview, "rollback", approvalArgs(downID), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, gb, newMCPGrant("rollback", downID, false)), "rollback", approvalArgs(downID), "plan_changed")
	if f.journal(t, 2) != before {
		t.Fatal("cross-route rollback changed history")
	}
	f.app(t, true)
	rollback := connectMCP(t, ga, newMCPGrant("rollback", downID, false))
	if e, failed, _ := nativeCHCall(t, rollback, "rollback", approvalArgs(downID)); failed || !e.OK {
		t.Fatalf("operator native rollback failed: %+v", e.Error)
	}
	nativeCHApprovalError(t, rollback, "rollback", approvalArgs(downID), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", downID, false)), "rollback", approvalArgs(downID), "plan_changed")
	f.app(t, false)
	f.journal(t, 4)
}
