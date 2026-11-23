// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// Reuse the cloud Git Data response fixture behind a genuine HTTPS instance.
// Only the incoming request is translated for the fixture's cloud assertions.
func cliGHESFixture(t *testing.T, corrupt bool) *httptest.Server {
	t.Helper()
	fixture := cliGitHubClient(t, corrupt, "sql")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/installation/api/v3"
		if !strings.HasPrefix(r.URL.Path, prefix+"/") || r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("GHES request lost its installation prefix or instance-specific token")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		request := r.Clone(r.Context())
		request.URL.Scheme, request.URL.Host = "https", "api.github.com"
		request.URL.Path = strings.TrimPrefix(request.URL.Path, prefix)
		response, err := fixture.Transport.RoundTrip(request)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = response.Body.Close() }()
		for name, values := range response.Header {
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}
		w.WriteHeader(response.StatusCode)
		if _, err := io.Copy(w, response.Body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func runGHESCLI(t *testing.T, server *httptest.Server, args ...string) (string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	root, g := newRoot("test", &out, &stderr, envFunc(map[string]string{
		"GOMIGRATE_GHES_URL": server.URL + "/installation/", "GOMIGRATE_GHES_TOKEN": "fixture-token", "GOMIGRATE_GITHUB_TOKEN": "cloud-secret-must-not-leak",
	}))
	g.githubClient = server.Client()
	root.SetArgs(args)
	err := root.ExecuteContext(t.Context())
	return out.String(), err
}

func TestGitHubEnterpriseSourceCLIUpAndIntegrity(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		name := "valid"
		if corrupt {
			name = "tampered"
		}
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			write(t, ".gomigrate.yaml", "migrations:\n  dir: ${UNSET_LOCAL_MIGRATIONS}\n")
			server := cliGHESFixture(t, corrupt)
			out, err := runGHESCLI(t, server, "--github-enterprise-source", "acme/catalog@"+cliGitHubCommit+":sql", "--driver", "sqlite", "--dsn", "ghes.db", "up")
			if corrupt {
				if err == nil {
					t.Fatal("corrupt enterprise blob was applied")
				}
			} else if err != nil || !strings.Contains(out, "Applied 1 migration(s)") {
				t.Fatalf("GHES up = %v\n%s", err, out)
			}
			db, err := sql.Open("sqlite", "ghes.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			query := "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='github_users'"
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

func TestGitHubEnterpriseSourceLintAndMCP(t *testing.T) {
	t.Chdir(t.TempDir())
	server := cliGHESFixture(t, false)
	spec := "acme/catalog@" + cliGitHubCommit + ":sql"
	if out, err := runGHESCLI(t, server, "--github-enterprise-source", spec, "--driver", "sqlite", "lint"); err != nil {
		t.Fatalf("no-DSN GHES lint = %v\n%s", err, out)
	}
	g := mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "sqlite", "GOMIGRATE_DSN": "${MISSING_DSN}", "GOMIGRATE_GHES_URL": server.URL + "/installation", "GOMIGRATE_GHES_TOKEN": "fixture-token", "GOMIGRATE_GITHUB_TOKEN": "cloud-secret-must-not-leak"})
	g.githubClient = server.Client()
	src, err := g.parseGitHubEnterpriseSource(spec)
	if err != nil {
		t.Fatal(err)
	}
	g.selectGitHubSource(*src)
	cs := connectMCP(t, g)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("GHES MCP lint = %+v", env)
	}
	if env, failed := call(t, cs, "create_migration", map[string]any{"name": "forbidden", "up": "CREATE TABLE forbidden(id INT);"}); !failed || env.OK {
		t.Fatalf("GHES MCP create = %+v", env)
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("read-only source created files: %v, %d files", err, len(entries))
	}
}

func TestGitHubEnterpriseSourceValidationAndIsolation(t *testing.T) {
	t.Chdir(t.TempDir())
	valid := "acme/catalog@" + cliGitHubCommit
	for _, base := range []string{"", "http://enterprise.example", "https://user:secret@enterprise.example", "https://enterprise.example?secret", "https://enterprise.example/#secret", "https://enterprise.example/api/v3", "https://enterprise.example/../secret"} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), "test", []string{"--github-enterprise-source", valid, "--driver", "sqlite", "lint"}, &out, &stderr, envFunc(map[string]string{"GOMIGRATE_GHES_URL": base}))
		if code != ExitError || strings.Contains(out.String()+stderr.String(), "secret") {
			t.Fatalf("instance validation exit=%d stdout=%s stderr=%s", code, &out, &stderr)
		}
		if base == "" && !strings.Contains(stderr.String(), "GOMIGRATE_GHES_URL") {
			t.Fatal("missing instance did not identify the required environment variable")
		}
	}
	for _, spec := range []string{"", "acme/catalog@main", "https://user:secret@enterprise.example/acme/catalog", valid + ":../sql"} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), "test", []string{"--github-enterprise-source=" + spec, "--driver", "sqlite", "lint"}, &out, &stderr, envFunc(map[string]string{"GOMIGRATE_GHES_URL": "https://enterprise.example"}))
		if code != ExitError || !strings.Contains(stderr.String(), "--github-enterprise-source") || strings.Contains(out.String()+stderr.String(), "secret") {
			t.Fatalf("source validation exit=%d stdout=%s stderr=%s", code, &out, &stderr)
		}
	}
	for _, args := range [][]string{{"--dir", "local", "lint"}, {"--dir=", "lint"}, {"--github-source", valid, "lint"}, {"--gitlab-source", valid, "lint"}, {"--s3-source", "s3://fixture-bucket/manifest.json#" + strings.Repeat("a", 64), "lint"}, {"init"}, {"create", "new_table"}} {
		args = append([]string{"--github-enterprise-source", valid, "--driver", "sqlite"}, args...)
		if _, err := run(t, map[string]string{"GOMIGRATE_GHES_URL": "https://enterprise.example"}, args...); err == nil {
			t.Fatalf("accepted incompatible source: %v", args)
		}
	}
	_, g := newRoot("test", &bytes.Buffer{}, &bytes.Buffer{}, envFunc(map[string]string{"GOMIGRATE_GHES_URL": "https://enterprise.example", "GOMIGRATE_GHES_TOKEN": "enterprise-token", "GOMIGRATE_GITHUB_TOKEN": "cloud-token"}))
	cloud, err := g.parseGitHubSource(valid)
	if err != nil || cloud.EnterpriseURL != "" || cloud.Token != "cloud-token" {
		t.Fatalf("cloud source = %+v, %v", cloud, err)
	}
	enterprise, err := g.parseGitHubEnterpriseSource(valid)
	if err != nil || enterprise.EnterpriseURL != "https://enterprise.example" || enterprise.Token != "enterprise-token" {
		t.Fatalf("enterprise source = %+v, %v", enterprise, err)
	}
	g.getenv = envFunc(map[string]string{"GOMIGRATE_GHES_URL": "https://enterprise.example", "GOMIGRATE_GITHUB_TOKEN": "cloud-token"})
	enterprise, err = g.parseGitHubEnterpriseSource(valid)
	if err != nil || enterprise.Token != "" {
		t.Fatalf("enterprise borrowed cloud token: %+v, %v", enterprise, err)
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("invalid flags created files: %v, %d files", err, len(entries))
	}
}
