// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"crypto/sha1"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

const cliGitHubCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const cliGitHubTree = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const cliGitHubSQL = "-- +migrate Up\nCREATE TABLE github_users (id INTEGER PRIMARY KEY);\n-- +migrate Down\nDROP TABLE github_users;\n"

type cliGitHubTransport func(*http.Request) (*http.Response, error)

func (fn cliGitHubTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func cliGitHubClient(t *testing.T, corrupt bool, dir string) *http.Client {
	t.Helper()
	hash := sha1.Sum([]byte(fmt.Sprintf("blob %d%c%s", len(cliGitHubSQL), 0, cliGitHubSQL)))
	blob := fmt.Sprintf("%x", hash)
	return &http.Client{Transport: cliGitHubTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "api.github.com" || r.Method != http.MethodGet {
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL)
			return nil, fmt.Errorf("unexpected request")
		}
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Errorf("explicit GitHub token missing")
		}
		var body string
		switch r.URL.Path {
		case "/repos/acme/catalog/git/commits/" + cliGitHubCommit:
			body = `{"sha":"` + cliGitHubCommit + `","tree":{"sha":"` + cliGitHubTree + `"}}`
		case "/repos/acme/catalog/git/trees/" + cliGitHubTree:
			if r.URL.Query().Get("recursive") != "1" {
				t.Error("tree must be recursive")
			}
			name := "1_users.sql"
			entries := []map[string]any{}
			if dir != "" {
				entries = append(entries, map[string]any{"path": dir, "mode": "040000", "type": "tree", "sha": strings.Repeat("c", 40)})
				name = dir + "/" + name
			}
			entries = append(entries, map[string]any{"path": name, "mode": "100644", "type": "blob", "sha": blob, "size": len(cliGitHubSQL)})
			data, err := json.Marshal(map[string]any{"sha": cliGitHubTree, "truncated": false, "tree": entries})
			if err != nil {
				t.Fatal(err)
			}
			body = string(data)
		case "/repos/acme/catalog/git/blobs/" + blob:
			body = cliGitHubSQL
			if corrupt {
				body = strings.ReplaceAll(body, "github_users", "github_other")
			}
		default:
			t.Errorf("unexpected GitHub API path: %s", r.URL.Path)
			return nil, fmt.Errorf("unexpected request")
		}
		return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(body)), Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
}

// Execute the same Cobra tree as Run, with a per-invocation HTTP client so
// network fixtures never mutate the process-wide default transport.
func runGitHubCLI(t *testing.T, client *http.Client, args ...string) (string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	root, g := newRoot("test", &out, &stderr, envFunc(map[string]string{"GOMIGRATE_GITHUB_TOKEN": "fixture-token"}))
	g.githubClient = client
	root.SetArgs(args)
	err := root.ExecuteContext(t.Context())
	return out.String(), err
}

func TestGitHubSourceCLIUpAndIntegrity(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("corrupt=%t", corrupt), func(t *testing.T) {
			t.Chdir(t.TempDir())
			// Neither a missing local directory nor an unresolved local-path variable
			// may affect the explicitly selected immutable GitHub source.
			write(t, ".gomigrate.yaml", "migrations:\n  dir: ${UNSET_LOCAL_MIGRATIONS}\n")
			client := cliGitHubClient(t, corrupt, "sql")
			args := []string{"--github-source", "acme/catalog@" + cliGitHubCommit + ":sql", "--driver", "sqlite", "--dsn", "github.db", "up"}
			out, err := runGitHubCLI(t, client, args...)
			if corrupt {
				if err == nil {
					t.Fatal("corrupt GitHub content was applied")
				}
			} else if err != nil || !strings.Contains(out, "Applied 1 migration(s)") {
				t.Fatalf("up = %v\n%s", err, out)
			}
			db, err := sql.Open("sqlite", "github.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			var n int
			if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='github_users'").Scan(&n); err != nil {
				t.Fatal(err)
			}
			want := 1
			if corrupt {
				want = 0
			}
			if n != want {
				t.Fatalf("GitHub migration table count = %d, want %d", n, want)
			}
		})
	}
}

func TestGitHubSourceLintAndMCP(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("migrations", 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/1_invalid.sql", "this is not migration SQL;")
	client := cliGitHubClient(t, false, "")
	args := []string{"--github-source", "acme/catalog@" + cliGitHubCommit, "--driver", "sqlite", "lint"}
	if out, err := runGitHubCLI(t, client, args...); err != nil {
		t.Fatalf("no-DSN GitHub lint = %v\n%s", err, out)
	}
	g := mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "sqlite", "GOMIGRATE_GITHUB_TOKEN": "fixture-token"})
	g.selectGitHubSource(migrate.GitHubSource{Owner: "acme", Repository: "catalog", Commit: cliGitHubCommit, Token: "fixture-token", Client: client})
	cs := connectMCP(t, g)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("GitHub MCP lint = %+v", env)
	}
	if env, failed := call(t, cs, "create_migration", map[string]any{"name": "forbidden", "up": "CREATE TABLE forbidden (id INT);"}); !failed || env.OK {
		t.Fatalf("GitHub MCP create = %+v", env)
	}
	files, err := os.ReadDir("migrations")
	if err != nil || len(files) != 1 {
		t.Fatalf("MCP create changed local migrations: %v, %d files", err, len(files))
	}
}

func TestGitHubSourceFlagValidation(t *testing.T) {
	t.Chdir(t.TempDir())
	specs := []string{"", "acme/catalog@main", "acme/catalog@abc", "https://user:secret@github.com/acme/catalog", "acme/catalog@" + cliGitHubCommit + ":", "acme/catalog@" + cliGitHubCommit + ":../sql", "acme/catalog@" + cliGitHubCommit + ":/sql", "acme/catalog@" + cliGitHubCommit + `:sql\child`}
	for _, spec := range specs {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), "test", []string{"--github-source=" + spec, "--driver", "sqlite", "lint"}, &out, &stderr, envFunc(nil))
		if code != ExitError || !strings.Contains(stderr.String(), "--github-source") {
			t.Fatalf("spec %q: exit %d, %s", spec, code, stderr.String())
		}
		if strings.Contains(stderr.String(), "secret") {
			t.Fatal("invalid source echoed credentials")
		}
	}
	for _, args := range [][]string{{"--dir", "local", "lint"}, {"--dir=", "lint"}, {"init"}, {"create", "new_table"}} {
		args = append([]string{"--github-source", "acme/catalog@" + cliGitHubCommit, "--driver", "sqlite"}, args...)
		if _, err := run(t, nil, args...); err == nil {
			t.Fatalf("accepted incompatible command: %v", args)
		}
	}
	files, err := os.ReadDir(".")
	if err != nil || len(files) != 0 {
		t.Fatalf("invalid flags created local files: %v, %d files", err, len(files))
	}
}
