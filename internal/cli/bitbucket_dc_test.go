// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"archive/tar"
	"bytes"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// Each invocation owns its TLS server and t.TempDir; cleanup closes transport
// and server before the temporary directory and SQLite database are removed.
func cliBitbucketDCFixture(t *testing.T, fail bool) (string, *http.Client) {
	t.Helper()
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	if err := w.WriteHeader(&tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, Format: tar.FormatPAX, PAXRecords: map[string]string{"comment": cliGitHubCommit}}); err != nil {
		t.Fatal(err)
	}
	for _, file := range []struct{ name, body string }{{"gomigrate-source/sql/nested/1_users.sql", cliBitbucketSQL}, {"gomigrate-source/sql/2_index.sql", cliBitbucketIndexSQL}} {
		if err := w.WriteHeader(&tar.Header{Name: file.name, Mode: 0o644, Size: int64(len(file.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(file.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/bitbucket/rest/api/1.0/projects/PROJ/repos/catalog/archive" || r.URL.Query().Get("at") != cliGitHubCommit || r.URL.Query().Get("format") != "tar" || r.URL.Query().Get("prefix") != "gomigrate-source/" || r.URL.Query().Get("path") != "sql" || r.Header.Get("Authorization") != "Bearer dc-only-token" {
			t.Error("unexpected Data Center pinned archive request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if fail {
			w.WriteHeader(http.StatusForbidden)
			if _, err := fmt.Fprint(w, "private-dc-backend-secret"); err != nil {
				t.Error(err)
			}
			return
		}
		w.Header().Set("Content-Type", "application/x-tar")
		if _, err := w.Write(archive.Bytes()); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	client := server.Client()
	t.Cleanup(client.CloseIdleConnections)
	return server.URL + "/bitbucket", client
}

func runBitbucketDCCLI(t *testing.T, base string, client *http.Client, args ...string) (string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	root, g := newRoot("test", &out, &stderr, envFunc(map[string]string{"GOMIGRATE_BITBUCKET_DC_URL": base, "GOMIGRATE_BITBUCKET_DC_TOKEN": "dc-only-token", "GOMIGRATE_BITBUCKET_TOKEN": "wrong-cloud-token"}))
	g.bitbucketClient = client
	root.SetArgs(args)
	err := root.ExecuteContext(t.Context())
	return out.String() + stderr.String(), err
}

func TestBitbucketDataCenterCLIUpAndRedactedFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			t.Chdir(t.TempDir())
			base, client := cliBitbucketDCFixture(t, fail)
			out, err := runBitbucketDCCLI(t, base, client, "--bitbucket-dc-source", "PROJ/catalog@"+cliGitHubCommit+":sql", "--driver", "sqlite", "--dsn", "dc.db", "up")
			if fail {
				if err == nil || strings.Contains(fmt.Sprint(err)+out, "private-dc-backend-secret") {
					t.Fatal("Data Center failure accepted or disclosed response")
				}
			} else if err != nil || !strings.Contains(out, "Applied 2 migration(s)") {
				t.Fatalf("Data Center Up=%v %s", err, out)
			}
			db, err := sql.Open("sqlite", "dc.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			var n int
			query := "SELECT count(*) FROM sqlite_master WHERE name='bitbucket_users_id'"
			if fail {
				query = "SELECT count(*) FROM sqlite_master WHERE type='table'"
			}
			if err = db.QueryRow(query).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != map[bool]int{false: 1, true: 0}[fail] {
				t.Fatal("actual SQLite effects differ from source result")
			}
		})
	}
}

func TestBitbucketDataCenterLintMCPReadOnly(t *testing.T) {
	t.Chdir(t.TempDir())
	base, client := cliBitbucketDCFixture(t, false)
	spec := "PROJ/catalog@" + cliGitHubCommit + ":sql"
	if out, err := runBitbucketDCCLI(t, base, client, "--bitbucket-dc-source", spec, "--driver", "postgres", "-o", "github", "lint"); err != nil || !strings.Contains(out, "file=sql/2_index.sql,title=gomigrate index-not-concurrent") {
		t.Fatalf("offline DC lint=%v %s", err, out)
	}
	g := mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "sqlite", "GOMIGRATE_DSN": "${UNUSED_DSN}", "GOMIGRATE_BITBUCKET_DC_URL": base, "GOMIGRATE_BITBUCKET_DC_TOKEN": "dc-only-token", "GOMIGRATE_BITBUCKET_TOKEN": "wrong-cloud-token"})
	g.bitbucketClient = client
	src, err := g.parseBitbucketDataCenterSource(spec)
	if err != nil {
		t.Fatal(err)
	}
	g.selectBitbucketDataCenterSource(*src)
	cs := connectMCP(t, g)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("DC MCP lint=%+v", env)
	}
	if env, failed := call(t, cs, "create_migration", map[string]any{"name": "forbidden", "up": "CREATE TABLE forbidden(id INT);"}); !failed || env.OK {
		t.Fatal("DC MCP source writable")
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatal("remote lint/MCP wrote local files")
	}
}

func TestBitbucketDataCenterFlagValidationAndTokenIsolation(t *testing.T) {
	t.Chdir(t.TempDir())
	valid := "PROJ/catalog@" + cliGitHubCommit
	_, missing := newRoot("test", &bytes.Buffer{}, &bytes.Buffer{}, envFunc(map[string]string{"GOMIGRATE_BITBUCKET_URL": "https://cloud.example", "GOMIGRATE_BITBUCKET_TOKEN": "wrong-cloud-token"}))
	if _, err := missing.parseBitbucketDataCenterSource(valid); err == nil || !strings.Contains(err.Error(), "GOMIGRATE_BITBUCKET_DC_URL") {
		t.Fatal("Data Center source did not require its dedicated URL")
	}
	for _, spec := range []string{"", "PROJ/catalog@main", "https://user:secret@host/repo", valid + ":", valid + ":../sql", valid + ":/sql", valid + `:sql\child`} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), "test", []string{"--bitbucket-dc-source=" + spec, "--driver", "sqlite", "lint"}, &out, &stderr, envFunc(nil))
		if code != ExitError || !strings.Contains(stderr.String(), "--bitbucket-dc-source") || strings.Contains(out.String()+stderr.String(), "secret") {
			t.Fatal("invalid DC source accepted or leaked input")
		}
	}
	for _, args := range [][]string{{"--dir", "local", "lint"}, {"--bitbucket-source", valid, "lint"}, {"--github-source", valid, "lint"}, {"--gitlab-source", valid, "lint"}, {"init"}, {"create", "forbidden"}} {
		args = append([]string{"--bitbucket-dc-source", valid, "--driver", "sqlite"}, args...)
		if _, err := runBitbucketDCCLI(t, "https://dc.example", nil, args...); err == nil {
			t.Fatal("incompatible source accepted")
		}
	}
	_, g := newRoot("test", &bytes.Buffer{}, &bytes.Buffer{}, envFunc(map[string]string{"GOMIGRATE_BITBUCKET_DC_URL": "https://dc.example", "GOMIGRATE_BITBUCKET_TOKEN": "wrong-cloud-token", "GOMIGRATE_GHES_TOKEN": "wrong-enterprise-token"}))
	src, err := g.parseBitbucketDataCenterSource("~operator/catalog@" + cliGitHubCommit)
	if err != nil || src.Token != "" || src.Project != "~operator" || src.BaseURL != "https://dc.example" {
		t.Fatal("DC source borrowed credentials or lost project")
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatal("invalid source created files")
	}
}
