// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

const cliBitbucketSQL = "-- +migrate Up\nCREATE TABLE IF NOT EXISTS bitbucket_users (id INTEGER PRIMARY KEY);\n-- +migrate Down\nDROP TABLE bitbucket_users;\n"
const cliBitbucketIndexSQL = "-- +migrate Up\nCREATE INDEX bitbucket_users_id ON bitbucket_users (id);\n-- +migrate Down\nDROP INDEX bitbucket_users_id;\n"

// The transport permits only Bitbucket's fixed API origin, then sends the real
// HTTP request to this invocation's local HTTPS fixture with its own TLS trust.
func cliBitbucketFixture(t *testing.T, mode string) *http.Client {
	t.Helper()
	const base = "/2.0/repositories/acme_team/catalog/"
	sourceBase := base + "src/" + cliGitHubCommit + "/"
	writeJSON := func(w http.ResponseWriter, value any) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(value); err != nil {
			t.Error(err)
		}
	}
	file := func(path, body string) map[string]any {
		return map[string]any{"type": "commit_file", "path": path, "commit": map[string]string{"hash": cliGitHubCommit}, "size": len(body), "attributes": []string{}}
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer bitbucket-fixture-token" || r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("unexpected Bitbucket method, token or content encoding")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case base + "commit/" + cliGitHubCommit:
			hash := cliGitHubCommit
			if mode == "wrong commit" {
				hash = strings.Repeat("b", 40)
			}
			writeJSON(w, map[string]string{"hash": hash})
		case sourceBase + "sql/":
			if r.URL.RawQuery == "format=meta" {
				writeJSON(w, map[string]any{"type": "commit_directory", "path": "sql", "commit": map[string]string{"hash": cliGitHubCommit}})
				return
			}
			if r.URL.Query().Get("pagelen") != "100" {
				t.Error("listing page must be bounded")
			}
			switch r.URL.Query().Get("page") {
			case "":
				writeJSON(w, map[string]any{"values": []any{map[string]any{"type": "commit_directory", "path": "sql/nested", "commit": map[string]string{"hash": cliGitHubCommit}}}, "next": "https://api.bitbucket.org" + sourceBase + "sql/?page=opaque-next&pagelen=100"})
			case "opaque-next":
				writeJSON(w, map[string]any{"values": []any{file("sql/2_index.sql", cliBitbucketIndexSQL)}})
			default:
				t.Errorf("unexpected opaque page cursor: %s", r.URL.RawQuery)
				w.WriteHeader(http.StatusBadRequest)
			}
		case sourceBase + "sql/nested/":
			if r.URL.Query().Get("pagelen") != "100" {
				t.Error("nested listing page must be bounded")
			}
			writeJSON(w, map[string]any{"values": []any{file("sql/nested/1_users.sql", cliBitbucketSQL)}})
		case sourceBase + "sql/nested/1_users.sql":
			if r.URL.RawQuery != "" {
				t.Error("raw SQL request must not carry listing query")
			}
			if mode == "missing" {
				w.WriteHeader(http.StatusNotFound)
				if _, err := fmt.Fprint(w, "private-bitbucket-backend-secret"); err != nil {
					t.Error(err)
				}
				return
			}
			if _, err := fmt.Fprint(w, cliBitbucketSQL); err != nil {
				t.Error(err)
			}
		case sourceBase + "sql/2_index.sql":
			if r.URL.RawQuery != "" {
				t.Error("raw SQL request must not carry listing query")
			}
			if _, err := fmt.Fprint(w, cliBitbucketIndexSQL); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected Bitbucket path: %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	localURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := server.Client().Transport
	return &http.Client{Transport: cliGitHubTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "api.bitbucket.org" {
			t.Error("Bitbucket source escaped its fixed API origin")
			return nil, fmt.Errorf("unexpected Bitbucket origin")
		}
		request := r.Clone(r.Context())
		request.URL.Host, request.Host = localURL.Host, localURL.Host
		return transport.RoundTrip(request)
	})}
}

func runBitbucketCLI(t *testing.T, client *http.Client, args ...string) (string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	root, g := newRoot("test", &out, &stderr, envFunc(map[string]string{"GOMIGRATE_BITBUCKET_TOKEN": "bitbucket-fixture-token", "GOMIGRATE_GITHUB_TOKEN": "wrong-cloud-token", "GOMIGRATE_GHES_TOKEN": "wrong-enterprise-token", "GOMIGRATE_GITLAB_TOKEN": "wrong-gitlab-token"}))
	g.bitbucketClient = client
	root.SetArgs(args)
	err := root.ExecuteContext(t.Context())
	return out.String(), err
}

func TestBitbucketSourceCLIUp(t *testing.T) {
	for _, mode := range []string{"valid", "wrong commit", "missing"} {
		t.Run(mode, func(t *testing.T) {
			t.Chdir(t.TempDir())
			write(t, ".gomigrate.yaml", "migrations:\n  dir: ${UNSET_LOCAL_MIGRATIONS}\n")
			client := cliBitbucketFixture(t, mode)
			out, err := runBitbucketCLI(t, client, "--bitbucket-source", "acme_team/catalog@"+cliGitHubCommit+":sql", "--driver", "sqlite", "--dsn", "bitbucket.db", "up")
			if mode == "valid" {
				if err != nil || !strings.Contains(out, "Applied 2 migration(s)") {
					t.Fatalf("Bitbucket up = %v\n%s", err, out)
				}
			} else if err == nil {
				t.Fatal("unresolved Bitbucket source was applied")
			}
			if strings.Contains(fmt.Sprint(err)+out, "private-bitbucket-backend-secret") {
				t.Fatal("raw API error leaked")
			}
			db, err := sql.Open("sqlite", "bitbucket.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			query := "SELECT count(*) FROM sqlite_master WHERE type='index' AND name='bitbucket_users_id'"
			if mode != "valid" {
				query = "SELECT count(*) FROM sqlite_master WHERE type='table'"
			}
			var n int
			if err := db.QueryRow(query).Scan(&n); err != nil {
				t.Fatal(err)
			}
			want := 0
			if mode == "valid" {
				want = 1
			}
			if n != want {
				t.Fatalf("object count=%d, want %d", n, want)
			}
		})
	}
}

func TestBitbucketSourceLintAndMCP(t *testing.T) {
	t.Chdir(t.TempDir())
	client := cliBitbucketFixture(t, "valid")
	spec := "acme_team/catalog@" + cliGitHubCommit + ":sql"
	out, err := runBitbucketCLI(t, client, "--bitbucket-source", spec, "--driver", "postgres", "-o", "github", "lint")
	if err != nil || !strings.Contains(out, "file=sql/2_index.sql,title=gomigrate index-not-concurrent") {
		t.Fatalf("no-DSN Bitbucket lint=%v\n%s", err, out)
	}
	g := mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "sqlite", "GOMIGRATE_DSN": "${MISSING_DSN}", "GOMIGRATE_BITBUCKET_TOKEN": "bitbucket-fixture-token"})
	g.bitbucketClient = client
	src, err := g.parseBitbucketSource(spec)
	if err != nil {
		t.Fatal(err)
	}
	g.selectBitbucketSource(*src)
	cs := connectMCP(t, g)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("Bitbucket MCP lint=%+v", env)
	}
	if env, failed := call(t, cs, "create_migration", map[string]any{"name": "forbidden", "up": "CREATE TABLE forbidden(id INT);"}); !failed || env.OK {
		t.Fatalf("Bitbucket MCP create=%+v", env)
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("readonly source changed files: %v, %d files", err, len(entries))
	}
}

func TestBitbucketSourceFlagValidationAndIsolation(t *testing.T) {
	t.Chdir(t.TempDir())
	valid := "acme_team/catalog@" + cliGitHubCommit
	for _, spec := range []string{"", "acme/catalog@main", "acme/catalog@abc", "https://user:secret@bitbucket.org/acme/catalog", valid + ":", valid + ":../sql", valid + ":/sql", valid + `:sql\child`} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), "test", []string{"--bitbucket-source=" + spec, "--driver", "sqlite", "lint"}, &out, &stderr, envFunc(nil))
		if code != ExitError || !strings.Contains(stderr.String(), "--bitbucket-source") || strings.Contains(out.String()+stderr.String(), "secret") {
			t.Fatalf("source validation exit=%d stdout=%s stderr=%s", code, &out, &stderr)
		}
	}
	digest := strings.Repeat("a", 64)
	for _, args := range [][]string{{"--dir", "local", "lint"}, {"--dir=", "lint"}, {"--github-source", "acme/catalog@" + cliGitHubCommit, "lint"}, {"--github-enterprise-source", "acme/catalog@" + cliGitHubCommit, "lint"}, {"--gitlab-source", "acme/catalog@" + cliGitHubCommit, "lint"}, {"--s3-source", "s3://fixture-bucket/manifest.json#" + digest, "lint"}, {"--gcs-source", "gs://fixture-bucket/manifest.json?generation=1#" + digest, "lint"}, {"init"}, {"create", "new_table"}} {
		args = append([]string{"--bitbucket-source", valid, "--driver", "sqlite"}, args...)
		if _, err := run(t, nil, args...); err == nil {
			t.Fatalf("accepted incompatible source: %v", args)
		}
	}
	_, g := newRoot("test", &bytes.Buffer{}, &bytes.Buffer{}, envFunc(map[string]string{"GOMIGRATE_GITHUB_TOKEN": "cloud-token", "GOMIGRATE_GHES_TOKEN": "enterprise-token", "GOMIGRATE_GITLAB_TOKEN": "gitlab-token"}))
	src, err := g.parseBitbucketSource(valid)
	if err != nil || src.Token != "" || src.Client != nil || src.Workspace != "acme_team" {
		t.Fatalf("Bitbucket borrowed another provider token: %+v, %v", src, err)
	}
	if _, err := g.parseGitHubSource(valid); err == nil {
		t.Fatal("Bitbucket legacy workspace grammar widened GitHub owner grammar")
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("invalid flags created files: %v, %d files", err, len(entries))
	}
}
