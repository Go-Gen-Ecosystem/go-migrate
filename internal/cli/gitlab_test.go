// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"crypto/sha1"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

const cliGitLabSQL = "-- +migrate Up\nCREATE TABLE IF NOT EXISTS gitlab_users (id INTEGER PRIMARY KEY);\nCREATE INDEX gitlab_users_id ON gitlab_users (id);\n-- +migrate Down\nDROP TABLE gitlab_users;\n"

// A per-test HTTPS server exercises the native HTTP client, encoded subgroup
// project, commit pin, tree pagination, metadata verification and raw blob bytes.
func cliGitLabFixture(t *testing.T, corrupt bool) *httptest.Server {
	t.Helper()
	hash := sha1.Sum([]byte(fmt.Sprintf("blob %d%c%s", len(cliGitLabSQL), 0, cliGitLabSQL)))
	blob := fmt.Sprintf("%x", hash)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "fixture-gitlab-token" || !strings.HasPrefix(r.URL.EscapedPath(), "/api/v4/projects/acme%2Fteam%2Fcatalog/repository/") {
			t.Errorf("unexpected GitLab credentials or project path: %s", r.URL.EscapedPath())
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		base := "/api/v4/projects/acme/team/catalog/repository/"
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET " + base + "commits/" + cliGitHubCommit:
			if _, err := fmt.Fprintf(w, `{"id":%q}`, cliGitHubCommit); err != nil {
				t.Error(err)
			}
		case "GET " + base + "tree":
			q := r.URL.Query()
			if q.Get("ref") != cliGitHubCommit || q.Get("per_page") != "100" || q.Get("pagination") != "keyset" {
				t.Error("GitLab tree must use pinned commit and bounded page size")
			}
			entries := []map[string]any{}
			switch {
			case q.Get("path") == "" && q.Get("recursive") == "false" && q.Get("page_token") == "":
				entries = append(entries, map[string]any{"id": strings.Repeat("c", 40), "name": "sql", "type": "tree", "path": "sql", "mode": "040000"})
			case q.Get("path") == "sql" && q.Get("recursive") == "true":
				switch q.Get("page_token") {
				case "":
					entries = append(entries, map[string]any{"id": strings.Repeat("d", 40), "name": "other", "type": "tree", "path": "sql/other", "mode": "040000"})
					next := r.URL.Query()
					next.Set("page_token", "fixture-next")
					w.Header().Set("Link", "<https://"+r.Host+r.URL.EscapedPath()+"?"+next.Encode()+">; rel=\"next\"")
				case "fixture-next":
					entries = append(entries, map[string]any{"id": blob, "name": "1_users.sql", "type": "blob", "path": "sql/1_users.sql", "mode": "100644"})
				default:
					t.Errorf("unexpected keyset page: %s", r.URL.RawQuery)
				}
			default:
				t.Errorf("unexpected tree query: %s", r.URL.RawQuery)
			}
			if err := json.NewEncoder(w).Encode(entries); err != nil {
				t.Error(err)
			}
		case "HEAD " + base + "files/sql/1_users.sql":
			if r.URL.Query().Get("ref") != cliGitHubCommit {
				t.Error("metadata ref is not pinned")
			}
			w.Header().Set("X-Gitlab-Size", fmt.Sprint(len(cliGitLabSQL)))
			w.Header().Set("X-Gitlab-Blob-Id", blob)
		case "GET " + base + "blobs/" + blob + "/raw":
			body := cliGitLabSQL
			if corrupt {
				body = strings.ReplaceAll(body, "gitlab_users", "gitlab_other")
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			if _, err := fmt.Fprint(w, body); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected GitLab request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func runGitLabCLI(t *testing.T, server *httptest.Server, args ...string) (string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	root, g := newRoot("test", &out, &stderr, envFunc(map[string]string{"GOMIGRATE_GITLAB_URL": server.URL, "GOMIGRATE_GITLAB_TOKEN": "fixture-gitlab-token"}))
	g.gitlabClient = server.Client()
	root.SetArgs(args)
	err := root.ExecuteContext(t.Context())
	return out.String(), err
}

func TestGitLabSourceCLIUpAndIntegrity(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("corrupt=%t", corrupt), func(t *testing.T) {
			t.Chdir(t.TempDir())
			write(t, ".gomigrate.yaml", "migrations:\n  dir: ${UNSET_LOCAL_MIGRATIONS}\n")
			server := cliGitLabFixture(t, corrupt)
			out, err := runGitLabCLI(t, server, "--gitlab-source", "acme/team/catalog@"+cliGitHubCommit+":sql", "--driver", "sqlite", "--dsn", "gitlab.db", "up")
			if corrupt {
				if err == nil {
					t.Fatal("corrupt GitLab blob was applied")
				}
			} else if err != nil || !strings.Contains(out, "Applied 1 migration(s)") {
				t.Fatalf("GitLab up = %v\n%s", err, out)
			}
			db, err := sql.Open("sqlite", "gitlab.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			query := "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='gitlab_users'"
			if corrupt {
				query = "SELECT count(*) FROM sqlite_master WHERE type='table'"
			}
			var n int
			if err := db.QueryRow(query).Scan(&n); err != nil {
				t.Fatal(err)
			}
			want := 1
			if corrupt {
				want = 0
			}
			if n != want {
				t.Fatalf("table count = %d, want %d", n, want)
			}
		})
	}
}

func TestGitLabSourceLintAndMCP(t *testing.T) {
	t.Chdir(t.TempDir())
	server := cliGitLabFixture(t, false)
	out, err := runGitLabCLI(t, server, "--gitlab-source", "acme/team/catalog@"+cliGitHubCommit+":sql", "--driver", "postgres", "-o", "github", "lint")
	if err != nil || !strings.Contains(out, "file=sql/1_users.sql,title=gomigrate index-not-concurrent") {
		t.Fatalf("no-DSN GitLab lint = %v\n%s", err, out)
	}
	g := mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "sqlite", "GOMIGRATE_DSN": "${MISSING_DSN}"})
	g.selectGitLabSource(migrate.GitLabSource{Project: "acme/team/catalog", Commit: cliGitHubCommit, Dir: "sql", BaseURL: server.URL, Token: "fixture-gitlab-token", Client: server.Client()})
	cs := connectMCP(t, g)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("GitLab MCP lint = %+v", env)
	}
	if env, failed := call(t, cs, "create_migration", map[string]any{"name": "forbidden", "up": "CREATE TABLE forbidden (id INT);"}); !failed || env.OK {
		t.Fatalf("GitLab MCP create = %+v", env)
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("read-only source changed files: %v, %d files", err, len(entries))
	}
}

func TestGitLabSourceFlagValidation(t *testing.T) {
	t.Chdir(t.TempDir())
	valid := "acme/team/catalog@" + cliGitHubCommit
	for _, spec := range []string{"", "acme/catalog@main", "acme/catalog@abc", "https://user:secret@gitlab.com/acme/catalog@" + cliGitHubCommit, "gitlab.com:acme/catalog@" + cliGitHubCommit, "acme/catalog?secret@" + cliGitHubCommit, "acme/../catalog@" + cliGitHubCommit, valid + ":", valid + ":../sql", valid + ":/sql", valid + `:sql\child`} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), "test", []string{"--gitlab-source=" + spec, "--driver", "sqlite", "lint"}, &out, &stderr, envFunc(nil))
		if code != ExitError || !strings.Contains(stderr.String(), "--gitlab-source") || strings.Contains(out.String()+stderr.String(), "secret") {
			t.Fatalf("validation exit=%d stdout=%s stderr=%s", code, &out, &stderr)
		}
	}
	for _, args := range [][]string{{"--dir", "local", "lint"}, {"--dir=", "lint"}, {"--github-source", "acme/catalog@" + cliGitHubCommit, "lint"}, {"--s3-source", "s3://fixture-bucket/manifest.json#" + strings.Repeat("a", 64), "lint"}, {"init"}, {"create", "new_table"}} {
		args = append([]string{"--gitlab-source", valid, "--driver", "sqlite"}, args...)
		if _, err := run(t, nil, args...); err == nil {
			t.Fatalf("accepted incompatible source: %v", args)
		}
	}
	for _, base := range []string{"http://gitlab.example", "https://user:secret@gitlab.example", "https://gitlab.example?secret", "https://gitlab.example/#secret"} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), "test", []string{"--gitlab-source", valid, "--driver", "sqlite", "lint"}, &out, &stderr, envFunc(map[string]string{"GOMIGRATE_GITLAB_URL": base}))
		if code != ExitError || !strings.Contains(stderr.String(), "GOMIGRATE_GITLAB_URL") || strings.Contains(stderr.String()+out.String(), "secret") {
			t.Fatalf("instance validation exit=%d stdout=%s stderr=%s", code, &out, &stderr)
		}
	}
	_, g := newRoot("test", &bytes.Buffer{}, &bytes.Buffer{}, envFunc(map[string]string{"GOMIGRATE_GITHUB_TOKEN": "wrong-provider"}))
	src, err := g.parseGitLabSource(valid)
	if err != nil || src.BaseURL != "https://gitlab.com" || src.Token != "" || src.Project != "acme/team/catalog" {
		t.Fatalf("GitLab defaults = %+v, %v", src, err)
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("invalid flags created files: %v, %d files", err, len(entries))
	}
}
