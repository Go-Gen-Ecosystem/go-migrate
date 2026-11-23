// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
)

const cliGCSSQL = "-- +migrate Up\nCREATE TABLE IF NOT EXISTS gcs_users (id INTEGER PRIMARY KEY);\nCREATE INDEX gcs_users_id ON gcs_users (id);\n-- +migrate Down\nDROP TABLE gcs_users;\n"

func cliGCSFixture(t *testing.T, mode string) (*http.Client, string, func() []string) {
	t.Helper()
	manifest := fmt.Sprintf(`[{"path":"1_users.sql","size":%d,"sha256":"%x","generation":"456"}]`, len(cliGCSSQL), sha256.Sum256([]byte(cliGCSSQL)))
	var mu sync.Mutex
	var requests []string
	client := &http.Client{Transport: cliGitHubTransport(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		requests = append(requests, r.URL.EscapedPath()+"?"+r.URL.RawQuery)
		mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.Host != "storage.googleapis.com" || r.Header.Get("Accept-Encoding") != "gzip" {
			t.Error("expected exact-byte GCS JSON API GET")
			return nil, fmt.Errorf("unexpected GCS request")
		}
		var body, generation string
		switch r.URL.EscapedPath() {
		case "/storage/v1/b/fixture-bucket/o/releases%2Fmanifest.json":
			body, generation = manifest, "123"
		case "/storage/v1/b/fixture-bucket/o/releases%2F1_users.sql":
			body, generation = cliGCSSQL, "456"
			if mode == "tampered" {
				body = strings.ReplaceAll(body, "gcs_users", "gcs_other")
			}
		default:
			t.Errorf("unexpected GCS object path: %s", r.URL.EscapedPath())
			return nil, fmt.Errorf("unexpected GCS object")
		}
		query := r.URL.Query()
		if len(query) != 2 || query.Get("alt") != "media" || query.Get("generation") != generation {
			t.Error("GCS request omitted its exact object generation")
			return nil, fmt.Errorf("unexpected GCS generation")
		}
		status := http.StatusOK
		if mode == "wrong generation" {
			generation = "999"
		}
		if mode == "missing" {
			status = http.StatusNotFound
			body = `{"error":{"message":"fixture-private-backend-secret"}}`
		}
		return &http.Response{StatusCode: status, ContentLength: int64(len(body)), Header: http.Header{"X-Goog-Generation": {generation}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	return client, fmt.Sprintf("gs://fixture-bucket/releases/manifest.json?generation=123#%x", sha256.Sum256([]byte(manifest))), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), requests...)
	}
}

func runGCSCLI(t *testing.T, client *http.Client, args ...string) (string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	root, g := newRoot("test", &out, &stderr, envFunc(nil))
	g.gcsClient = client
	root.SetArgs(args)
	err := root.ExecuteContext(t.Context())
	return out.String(), err
}

func TestGCSSourceCLIUpAndIntegrity(t *testing.T) {
	for _, mode := range []string{"valid", "wrong generation", "missing", "tampered"} {
		t.Run(mode, func(t *testing.T) {
			t.Chdir(t.TempDir())
			write(t, ".gomigrate.yaml", "migrations:\n  dir: ${UNSET_LOCAL_MIGRATIONS}\n")
			client, spec, requests := cliGCSFixture(t, mode)
			out, err := runGCSCLI(t, client, "--gcs-source", spec, "--driver", "sqlite", "--dsn", "gcs.db", "up")
			if mode == "valid" {
				if err != nil || !strings.Contains(out, "Applied 1 migration(s)") {
					t.Fatalf("GCS up = %v\n%s", err, out)
				}
			} else if err == nil {
				t.Fatal("unverified GCS object was applied")
			}
			if strings.Contains(fmt.Sprint(err)+out, "fixture-private-backend-secret") {
				t.Fatal("GCS backend error leaked raw details")
			}
			wantRequests := []string{"/storage/v1/b/fixture-bucket/o/releases%2Fmanifest.json?alt=media&generation=123"}
			if mode == "valid" || mode == "tampered" {
				wantRequests = append(wantRequests, "/storage/v1/b/fixture-bucket/o/releases%2F1_users.sql?alt=media&generation=456")
			}
			// In particular, a response reporting another generation must fail
			// after one request, without retrying an unpinned/latest object.
			if got := requests(); !reflect.DeepEqual(got, wantRequests) {
				t.Fatalf("GCS requests = %v, want %v", got, wantRequests)
			}
			db, err := sql.Open("sqlite", "gcs.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			query := "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='gcs_users'"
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
				t.Fatalf("table count = %d, want %d", n, want)
			}
		})
	}
}

func TestGCSSourceLintAndMCP(t *testing.T) {
	t.Chdir(t.TempDir())
	client, spec, _ := cliGCSFixture(t, "valid")
	out, err := runGCSCLI(t, client, "--gcs-source", spec, "--driver", "postgres", "--output", "github", "lint")
	if err != nil || !strings.Contains(out, "file=1_users.sql,title=gomigrate index-not-concurrent") || strings.Contains(out, "migrations/") {
		t.Fatalf("no-DSN GCS lint = %v\n%s", err, out)
	}
	g := mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "sqlite", "GOMIGRATE_DSN": "${MISSING_DSN}"})
	g.gcsClient = client
	src, err := g.parseGCSSource(spec)
	if err != nil {
		t.Fatal(err)
	}
	g.selectGCSSource(*src)
	cs := connectMCP(t, g)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("GCS MCP lint = %+v", env)
	}
	if env, failed := call(t, cs, "create_migration", map[string]any{"name": "forbidden", "up": "CREATE TABLE forbidden(id INT);"}); !failed || env.OK {
		t.Fatalf("GCS MCP create = %+v", env)
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("read-only source changed files: %v, %d files", err, len(entries))
	}
}

func TestGCSSourceFlagValidation(t *testing.T) {
	t.Chdir(t.TempDir())
	digest := strings.Repeat("a", 64)
	valid := "gs://fixture-bucket/releases/manifest.json?generation=123#" + digest
	for _, spec := range []string{"", "https://fixture-bucket/manifest.json?generation=123#" + digest, "gs://user:secret@fixture-bucket/manifest.json?generation=123#" + digest, "gs://fixture-bucket/manifest.json?generation=123&token=secret#" + digest, "gs://fixture-bucket/manifest.json?generation=123&generation=456#" + digest, "gs://fixture-bucket/manifest.json#" + digest, "gs://fixture-bucket/manifest.json?generation=0#" + digest, "gs://fixture-bucket/manifest.json?generation=-1#" + digest, "gs://fixture-bucket/manifest.json?generation=01#" + digest, "gs://fixture-bucket/manifest.json?generation=9223372036854775808#" + digest, "gs://fixture-bucket/../manifest.json?generation=123#" + digest, "gs://fixture-bucket/manifest.json?generation=123#abc"} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), "test", []string{"--gcs-source=" + spec, "--driver", "sqlite", "lint"}, &out, &stderr, envFunc(nil))
		if code != ExitError || !strings.Contains(stderr.String(), "--gcs-source") || strings.Contains(out.String()+stderr.String(), "secret") {
			t.Fatalf("source validation exit=%d stdout=%s stderr=%s", code, &out, &stderr)
		}
	}
	for _, args := range [][]string{{"--dir", "local", "lint"}, {"--dir=", "lint"}, {"--github-source", "acme/catalog@" + cliGitHubCommit, "lint"}, {"--github-enterprise-source", "acme/catalog@" + cliGitHubCommit, "lint"}, {"--gitlab-source", "acme/catalog@" + cliGitHubCommit, "lint"}, {"--s3-source", "s3://fixture-bucket/manifest.json#" + digest, "lint"}, {"init"}, {"create", "new_table"}} {
		args = append([]string{"--gcs-source", valid, "--driver", "sqlite"}, args...)
		if _, err := run(t, nil, args...); err == nil {
			t.Fatalf("accepted incompatible source: %v", args)
		}
	}
	_, g := newRoot("test", &bytes.Buffer{}, &bytes.Buffer{}, envFunc(nil))
	src, err := g.parseGCSSource(valid)
	if err != nil || src.Client != nil || src.ManifestGeneration != 123 {
		t.Fatalf("default GCS source = %+v, %v", src, err)
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("invalid flags created files: %v, %d files", err, len(entries))
	}
}
