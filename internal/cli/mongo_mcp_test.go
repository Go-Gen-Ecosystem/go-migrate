// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// Public MCP calls must reject unapproved writes before even reading connection
// configuration. Invalid/missing MongoDB configuration cannot mask that gate.
func TestMongoMCPGrantRefusalPrecedesConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		grant      *mcpGrant
		arguments  map[string]any
	}{
		{"apply without grant", "apply", nil, map[string]any{"confirm": true, "plan_id": "reviewed"}},
		{"rollback without grant", "rollback", nil, map[string]any{"confirm": true, "plan_id": "reviewed"}},
		{"wrong operation", "rollback", newMCPGrant("apply", "reviewed", false), map[string]any{"confirm": true, "plan_id": "reviewed"}},
		{"wrong plan", "apply", newMCPGrant("apply", "reviewed", false), map[string]any{"confirm": true, "plan_id": "other"}},
		{"unapproved override", "apply", newMCPGrant("apply", "reviewed", false), map[string]any{"confirm": true, "plan_id": "reviewed", "allow_lint_errors": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lookups atomic.Int32
			g := mcpGlobals(nil)
			g.getenv = func(key string) (string, bool) {
				lookups.Add(1)
				if key == "GOMIGRATE_DRIVER" {
					return "mongodb", true
				}
				return "", false
			}
			env, isError := call(t, connectMCP(t, g, tc.grant), tc.tool, tc.arguments)
			if !isError || env.OK || env.Error == nil || env.Error.Code != "operator_approval_required" || lookups.Load() != 0 {
				t.Fatalf("approval gate reached configuration: code=%v lookups=%d", env.Error, lookups.Load())
			}
			if tc.grant != nil && tc.grant.used.Load() {
				t.Fatal("mismatched request spent the operator grant")
			}
		})
	}
}

func TestMongoMCPGrantIsSpentOnOfflineDispatchFailure(t *testing.T) {
	for _, action := range []string{"apply", "rollback"} {
		t.Run(action, func(t *testing.T) {
			g := mongoMCPRejectedSession()
			lookup := g.getenv
			var lookups atomic.Int32
			g.getenv = func(key string) (string, bool) { lookups.Add(1); return lookup(key) }
			grant := newMCPGrant(action, "reviewed", false)
			client := connectMCP(t, g, grant)
			env, isError := call(t, client, action, map[string]any{"confirm": true, "plan_id": "reviewed"})
			if !isError || env.Error == nil || env.Error.Code != "invalid_argument" || !grant.used.Load() || lookups.Load() == 0 {
				t.Fatalf("authorized failed attempt did not spend grant: %+v, used=%t", env, grant.used.Load())
			}
			before := lookups.Load()
			env, isError = call(t, client, action, map[string]any{"confirm": true, "plan_id": "reviewed"})
			if !isError || env.Error == nil || env.Error.Code != "operator_approval_required" || lookups.Load() != before {
				t.Fatalf("spent grant retried connection setup: %+v", env)
			}
		})
	}
}

// A native-only invalid setting is refused before mongo.Connect, so these
// default-suite tests require no daemon or external network service.
func mongoMCPRejectedSession() *globals {
	g := mcpGlobals(nil)
	g.overrides.Driver = "mongodb"
	g.overrides.DSN = "mongodb://never-contacted.invalid/catalog_test"
	g.overrides.Table = "unsupported_custom_history"
	return g
}

func TestMongoMCPReadOnlyDispatchUsesNativeSessionAndPreservesGrant(t *testing.T) {
	g := mongoMCPRejectedSession()
	grant := newMCPGrant("apply", "reviewed", false)
	client := connectMCP(t, g, grant)
	for _, tool := range []string{"status", "validate", "plan", "apply", "rollback"} {
		env, isError := call(t, client, tool, nil)
		if !isError || env.Error == nil || env.Error.Code != "invalid_argument" || !strings.Contains(env.Error.Message, "MongoDB uses its own history") {
			t.Fatalf("%s did not use native session validation: %+v", tool, env)
		}
		if grant.used.Load() {
			t.Fatalf("%s preview spent an operator execution grant", tool)
		}
	}
}

func TestMongoMCPHasNoBootstrapAndCannotCreateSQL(t *testing.T) {
	root := t.TempDir()
	neverCreated := filepath.Join(root, "never-created")
	g := mcpGlobals(nil)
	g.overrides.Driver = "mongodb"
	g.overrides.Dir = neverCreated
	client := connectMCP(t, g)
	tools, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == "bootstrap" || tool.Name == "init" {
			t.Fatal("agent server exposes MongoDB bootstrap")
		}
	}
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "bootstrap", Arguments: map[string]any{}})
	if err == nil && !result.IsError {
		t.Fatal("unregistered bootstrap tool was accepted")
	}
	env, isError := call(t, client, "create_migration", map[string]any{"name": "users", "up": "CREATE TABLE users (id INTEGER);"})
	if !isError || env.Error == nil || env.Error.Code != "invalid_argument" || !strings.Contains(env.Error.Message, "MongoDB") {
		t.Fatalf("native source accepted SQL authoring: %+v", env)
	}
	if _, err := os.Stat(neverCreated); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("SQL authoring created native-source files: %v", err)
	}
}

func TestMongoMCPLintValidatesNativeCatalogWithoutDatabase(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "1_seed.up.json")
	if err := os.WriteFile(file, []byte(`[{"insert":"items","documents":[{"_id":{"$numberLong":"9007199254740993"}}]}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	g := mcpGlobals(nil)
	g.overrides.Driver = "mongodb"
	g.overrides.Dir = dir
	client := connectMCP(t, g)
	env, isError := call(t, client, "lint", nil)
	if isError || !env.OK || !strings.Contains(string(env.Data), `"findings":[]`) {
		t.Fatalf("offline native catalog validation failed: %+v", env)
	}
	if err := os.WriteFile(file, []byte(`[{"delete":"items","deletes":[{"query":{"kind":"selected"},"limit":0}]}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	env, isError = call(t, client, "lint", nil)
	if !isError || env.OK || env.Error == nil || !strings.Contains(env.Error.Message, "command 1") {
		t.Fatalf("malformed native selector passed MCP validation: %+v", env)
	}
}

func TestMongoMCPUnknownCommitEnvelopeDoesNotClaimZeroApplied(t *testing.T) {
	result := runJSON{Direction: "up", Applied: []migrationJSON{}}
	err := errors.Join(migrate.ErrCommitOutcomeUnknown, errors.New("redacted transport failure"))
	response, env, toolErr := respond("apply", nativeRunData(result, err), nativeGrantError(err))
	if toolErr != nil || !response.IsError || env.Error == nil || env.Error.Code != "commit_outcome_unknown" || env.Data != nil {
		t.Fatalf("uncertain commit claimed an execution result: %+v, %v", env, toolErr)
	}
	data, marshalErr := json.Marshal(env)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if _, exists := fields["data"]; exists || strings.Contains(string(data), `"applied"`) {
		t.Fatalf("serialized uncertain outcome included applied state: %s", data)
	}
}
