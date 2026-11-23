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
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/mongodb"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const nativeMongoCLIUp = `[
{"create":"items"},
{"createIndexes":"items","indexes":[{"key":{"second":1,"first":-1},"name":"ordered_compound"}]},
{"insert":"items","documents":[{"_id":{"$oid":"507f1f77bcf86cd799439011"},"kind":"selected","n":{"$numberLong":"9007199254740993"}},{"_id":{"$oid":"507f1f77bcf86cd799439012"},"kind":"keep","n":{"$numberLong":"1"}}]}]`
const nativeMongoCLIDown = `[{"delete":"items","deletes":[{"q":{"kind":"selected","_id":{"$oid":"507f1f77bcf86cd799439011"}},"limit":1}]}]`

type nativeMongoCLIDialer struct{}

func (nativeMongoCLIDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errors.New("invalid local fixture destination")
	}
	ip := net.ParseIP(host)
	if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
		return nil, errors.New("non-loopback fixture destination refused")
	}
	return (&net.Dialer{}).DialContext(ctx, network, address)
}

func nativeMongoCLIFixture(t *testing.T) (*mongo.Client, *url.URL) {
	t.Helper()
	configured := os.Getenv("GOMIGRATE_TEST_MONGODB")
	if configured == "" {
		t.Skip("GOMIGRATE_TEST_MONGODB not set (owned loopback replica set only)")
	}
	u, err := url.Parse(configured)
	if err != nil || u.Scheme != "mongodb" || u.Host == "" || strings.Contains(u.Host, ",") {
		t.Fatal("native CLI fixture requires one explicit loopback mongodb:// seed")
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
		t.Fatal("native CLI fixture refuses non-loopback hosts")
	}
	query := u.Query()
	query.Set("directConnection", "true")
	query.Set("serverSelectionTimeoutMS", "5000")
	query.Set("connectTimeoutMS", "5000")
	u.RawQuery = query.Encode()
	client, err := mongo.Connect(options.Client().ApplyURI(u.String()).SetDirect(true).SetTimeout(10 * time.Second).SetDialer(nativeMongoCLIDialer{}))
	if err != nil {
		t.Fatal("cannot connect native CLI local fixture")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := client.Disconnect(ctx); err != nil {
			t.Error("native CLI fixture client did not disconnect cleanly")
		}
	})
	if err := client.Ping(t.Context(), nil); err != nil {
		t.Fatal("native CLI fixture is unavailable")
	}
	return client, u
}

func nativeMongoCLIData(t *testing.T, client *mongo.Client, endpoint *url.URL) (*mongo.Database, map[string]string) {
	t.Helper()
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		t.Fatal(err)
	}
	name := "gomigrate_cli_test_" + hex.EncodeToString(token[:])
	existing, err := client.ListDatabaseNames(t.Context(), bson.D{{Key: "name", Value: name}})
	if err != nil || len(existing) != 0 {
		t.Fatal("cannot establish ownership of fresh native CLI fixture database")
	}
	db := client.Database(name)
	t.Logf("owned fixture database=%s; owner=%s; termination=test cleanup; drop only this new database", name, t.Name())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		t.Logf("dropping exclusively owned fixture database=%s", name)
		if err := db.Drop(ctx); err != nil {
			t.Error("native CLI owned database cleanup failed")
		}
	})
	u := *endpoint
	u.Path, u.RawPath = "/"+name, ""
	return db, map[string]string{"GOMIGRATE_DRIVER": "mongodb", "GOMIGRATE_DSN": u.String()}
}

func nativeMongoCLIFiles(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll("migrations/nested", 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/nested/1_seed.up.json", nativeMongoCLIUp)
	write(t, "migrations/nested/1_seed.down.json", nativeMongoCLIDown)
}

func nativeMongoRun(t *testing.T, env map[string]string, args ...string) (testEnvelope, int, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "test", append([]string{"-o", "json"}, args...), &out, &stderr, envFunc(env))
	return decode(t, out.String()), code, out.String() + stderr.String()
}

func nativeMongoBootstrap(t *testing.T, env map[string]string) {
	t.Helper()
	e, code, output := nativeMongoRun(t, env, "bootstrap")
	if code != ExitOK || !e.OK {
		t.Fatalf("native bootstrap failed: exit=%d output=%s", code, output)
	}
}

func nativeMongoCount(t *testing.T, db *mongo.Database, collection string, filter any) int64 {
	t.Helper()
	n, err := db.Collection(collection).CountDocuments(t.Context(), filter)
	if err != nil {
		t.Fatal("cannot read local native CLI fixture state")
	}
	return n
}

// Ordered BSON is transported as canonical Extended JSON STRINGS. JSON object
// member order can be lost by MCP intermediaries; a string preserves command
// identity, selector order, compound index order and precise BSON numeric types.
func nativeMongoCheckPlan(t *testing.T, e testEnvelope, direction migrate.Direction) string {
	t.Helper()
	var plan struct {
		PlanID     string `json:"plan_id"`
		Migrations []struct {
			Commands []string `json:"commands"`
		} `json:"migrations"`
	}
	if err := json.Unmarshal(e.Data, &plan); err != nil || plan.PlanID == "" || len(plan.Migrations) != 1 {
		t.Fatalf("native preview missing one ordered command plan: %s err=%v", e.Data, err)
	}
	catalog, err := mongodb.OpenCatalog(os.DirFS("migrations"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := catalog.Commands("1", direction)
	if err != nil {
		t.Fatal(err)
	}
	commands := plan.Migrations[0].Commands
	if len(commands) != len(want) {
		t.Fatalf("preview contains %d commands, want %d", len(commands), len(want))
	}
	for i, command := range commands {
		var actual bson.Raw
		if err := bson.UnmarshalExtJSON([]byte(command), true, &actual); err != nil || !bytes.Equal(actual, want[i]) {
			t.Fatalf("command %d lost BSON order/type/content during preview transport: err=%v", i, err)
		}
		canonical, err := bson.MarshalExtJSON(want[i], true, false)
		if err != nil || command != string(canonical) {
			t.Fatalf("command %d is not exact canonical Extended JSON", i)
		}
	}
	return plan.PlanID
}

func nativeMongoMCPPreview(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, direction migrate.Direction) string {
	t.Helper()
	result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	structured, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	e := decode(t, string(structured))
	if tool == "plan" {
		if result.IsError || !e.OK {
			t.Fatalf("native MCP plan failed: %+v", e.Error)
		}
	} else if !result.IsError || e.Error == nil || e.Error.Code != "confirmation_required" {
		t.Fatalf("native %s did not return an unconfirmed preview: %+v", tool, e.Error)
	}
	id := nativeMongoCheckPlan(t, e, direction)
	textCount := 0
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			textCount++
			if textID := nativeMongoCheckPlan(t, decode(t, text.Text), direction); textID != id {
				t.Fatal("MCP serialized text and structured preview disagree")
			}
		}
	}
	if textCount == 0 {
		t.Fatal("native MCP preview omitted its portable serialized text representation")
	}
	return id
}

func TestMongoDBNativeCLIWorkflow(t *testing.T) {
	client, endpoint := nativeMongoCLIFixture(t)
	t.Chdir(t.TempDir())
	nativeMongoCLIFiles(t)
	db, env := nativeMongoCLIData(t, client, endpoint)
	if e, code, _ := nativeMongoRun(t, env, "up", "--dry-run"); code != ExitError || e.Error == nil || e.Error.Code != "approval_target_unavailable" {
		t.Fatalf("uninitialized native dry-run=%d %+v", code, e.Error)
	}
	names, err := db.ListCollectionNames(t.Context(), bson.D{})
	if err != nil || len(names) != 0 {
		t.Fatal("native dry-run initialized metadata or application collections")
	}
	nativeMongoBootstrap(t, env)
	e, code, output := nativeMongoRun(t, env, "up", "--dry-run")
	if code != ExitOK || !e.OK {
		t.Fatalf("native CLI dry-run=%d %s", code, output)
	}
	id := nativeMongoCheckPlan(t, e, migrate.Up)
	if nativeMongoCount(t, db, "items", bson.D{}) != 0 {
		t.Fatal("native CLI preview wrote application documents")
	}
	if e, code, _ := nativeMongoRun(t, env, "up"); code != ExitError || e.Error == nil {
		t.Fatal("native CLI execution accepted no expected-plan ID")
	}
	if e, code, output := nativeMongoRun(t, env, "up", "--expect-plan", id); code != ExitOK || !e.OK {
		t.Fatalf("native CLI apply=%d %s", code, output)
	}
	if nativeMongoCount(t, db, "items", bson.D{}) != 2 {
		t.Fatal("native CLI apply did not commit both typed documents")
	}
	if e, code, output := nativeMongoRun(t, env, "status"); code != ExitOK || !e.OK {
		t.Fatalf("native CLI status=%d %s", code, output)
	}
	if e, code, _ := nativeMongoRun(t, env, "up", "--expect-plan", id); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" {
		t.Fatalf("native CLI stale apply=%d %+v", code, e.Error)
	}
	e, code, output = nativeMongoRun(t, env, "down", "--dry-run")
	if code != ExitOK || !e.OK {
		t.Fatalf("native CLI down preview=%d %s", code, output)
	}
	downID := nativeMongoCheckPlan(t, e, migrate.Down)
	if e, code, output := nativeMongoRun(t, env, "down", "--expect-plan", downID); code != ExitOK || !e.OK {
		t.Fatalf("native CLI rollback=%d %s", code, output)
	}
	if nativeMongoCount(t, db, "items", bson.D{}) != 1 || nativeMongoCount(t, db, "items", bson.D{{Key: "kind", Value: "keep"}}) != 1 {
		t.Fatal("native CLI rollback lost its exact selector")
	}
}

func TestMongoDBNativeMCPOperatorWorkflow(t *testing.T) {
	client, endpoint := nativeMongoCLIFixture(t)
	t.Chdir(t.TempDir())
	nativeMongoCLIFiles(t)
	a, envA := nativeMongoCLIData(t, client, endpoint)
	b, envB := nativeMongoCLIData(t, client, endpoint)
	nativeMongoBootstrap(t, envA)
	nativeMongoBootstrap(t, envB)
	ga, gb := mcpGlobals(envA), mcpGlobals(envB)
	preview := connectMCP(t, ga)
	tools, err := preview.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if strings.Contains(strings.ToLower(tool.Name), "bootstrap") || strings.Contains(strings.ToLower(tool.Name), "initializ") {
			t.Fatalf("MCP exposed operator bootstrap tool %s", tool.Name)
		}
	}
	id := nativeMongoMCPPreview(t, preview, "plan", nil, migrate.Up)
	if next := nativeMongoMCPPreview(t, preview, "apply", nil, migrate.Up); next != id {
		t.Fatal("unconfirmed apply changed its native plan")
	}
	assertApprovalError(t, preview, "apply", approvalArgs(id), "operator_approval_required")
	if nativeMongoCount(t, a, "items", bson.D{}) != 0 {
		t.Fatal("client-only confirmation wrote native application data")
	}
	crossApply := connectMCP(t, gb, newMCPGrant("apply", id, false))
	assertApprovalError(t, crossApply, "apply", approvalArgs(id), "plan_changed")
	if nativeMongoCount(t, b, "items", bson.D{}) != 0 {
		t.Fatal("cross-database native apply wrote destination data")
	}
	approved := connectMCP(t, ga, newMCPGrant("apply", id, false))
	if next := nativeMongoMCPPreview(t, approved, "apply", nil, migrate.Up); next != id {
		t.Fatal("operator-granted preview changed its plan")
	}
	assertSuccessfulApproval(t, approved, "apply", id)
	assertApprovalError(t, approved, "apply", approvalArgs(id), "operator_approval_required")
	assertApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", id, false)), "apply", approvalArgs(id), "plan_changed")
	if nativeMongoCount(t, a, "items", bson.D{}) != 2 {
		t.Fatal("native MCP apply failed or replayed its batch")
	}
	// Give B the identical applied version and application state using B's own
	// approval. Its rollback is now valid, so A's rejected grant isolates target
	// identity instead of merely failing because B has no applied migrations.
	bPlan, bCode, bOutput := nativeMongoRun(t, envB, "up", "--dry-run")
	if bCode != ExitOK || !bPlan.OK {
		t.Fatalf("destination's own native preview=%d %s", bCode, bOutput)
	}
	bID := nativeMongoCheckPlan(t, bPlan, migrate.Up)
	if e, code, output := nativeMongoRun(t, envB, "up", "--expect-plan", bID); code != ExitOK || !e.OK {
		t.Fatalf("destination's own approved apply=%d %s", code, output)
	}
	downArgs := map[string]any{"direction": "down", "steps": 1}
	downID := nativeMongoMCPPreview(t, preview, "plan", downArgs, migrate.Down)
	if next := nativeMongoMCPPreview(t, preview, "rollback", map[string]any{"steps": 1}, migrate.Down); next != downID {
		t.Fatal("native rollback preview changed its plan")
	}
	rollbackArgs := approvalArgs(downID)
	rollbackArgs["steps"] = 1
	assertApprovalError(t, preview, "rollback", rollbackArgs, "operator_approval_required")
	assertApprovalError(t, connectMCP(t, gb, newMCPGrant("rollback", downID, false)), "rollback", rollbackArgs, "plan_changed")
	historyRows := bson.D{{Key: "_id", Value: bson.D{{Key: "$ne", Value: "__coordinator"}}}}
	if nativeMongoCount(t, b, "items", bson.D{}) != 2 || nativeMongoCount(t, b, "gomigrate_history", historyRows) != 1 || nativeMongoCount(t, a, "items", bson.D{}) != 2 {
		t.Fatal("unapproved/cross-database rollback changed native application data")
	}
	rollback := connectMCP(t, ga, newMCPGrant("rollback", downID, false))
	if e, failed := call(t, rollback, "rollback", rollbackArgs); failed || !e.OK {
		t.Fatalf("operator native rollback failed: %+v", e.Error)
	}
	assertApprovalError(t, rollback, "rollback", rollbackArgs, "operator_approval_required")
	assertApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", downID, false)), "rollback", rollbackArgs, "plan_changed")
	if nativeMongoCount(t, a, "items", bson.D{}) != 1 || nativeMongoCount(t, a, "items", bson.D{{Key: "kind", Value: "keep"}}) != 1 {
		t.Fatal("native MCP rollback did not retain the unmatched keeper")
	}
	if nativeMongoCount(t, b, "items", bson.D{}) != 2 || nativeMongoCount(t, b, "gomigrate_history", historyRows) != 1 {
		t.Fatal("source rollback or stale grant replay changed the independently applied destination")
	}
}

func TestMongoDBNativeCLIErrorPrivacy(t *testing.T) {
	t.Chdir(t.TempDir())
	nativeMongoCLIFiles(t)
	env := map[string]string{"GOMIGRATE_DRIVER": "mongodb", "GOMIGRATE_DSN": "mongodb://fixture-user:fixture-secret@127.0.0.1:bad-port/private-database"}
	e, code, output := nativeMongoRun(t, env, "up", "--dry-run")
	if code != ExitError || e.Error == nil {
		t.Fatal("malformed MongoDB connection was accepted")
	}
	for _, secret := range []string{"fixture-user", "fixture-secret", "private-database", "bad-port"} {
		if strings.Contains(output, secret) {
			t.Errorf("native CLI connection error exposed %q", secret)
		}
	}
	write(t, "migrations/nested/1_seed.up.json", `[{"insert":"items","documents":[{"secret":"private-command-value"}],"writeConcern":{"w":1}}]`)
	e, code, output = nativeMongoRun(t, env, "lint")
	if code != ExitError || e.Error == nil || strings.Contains(output, "private-command-value") || strings.Contains(output, "fixture-secret") {
		t.Fatal("native lint accepted unsupported command settings or exposed private values")
	}
}
