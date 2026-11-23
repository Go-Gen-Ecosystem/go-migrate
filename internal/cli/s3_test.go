// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	migrate "github.com/go-gen-ecosystem/go-migrate"
)

const cliS3SQL = "-- +migrate Up\nCREATE TABLE IF NOT EXISTS s3_users (id INTEGER PRIMARY KEY);\nCREATE INDEX s3_users_id ON s3_users (id);\n-- +migrate Down\nDROP TABLE s3_users;\n"

type cliS3Reader func(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)

func (fn cliS3Reader) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return fn(ctx, in, opts...)
}

// The fixture returns real SDK API responses through the production source path.
func cliS3Fixture(t *testing.T) (migrate.S3ObjectReader, string) {
	t.Helper()
	manifest := fmt.Sprintf(`[{"path":"1_users.sql","size":%d,"sha256":"%x"}]`, len(cliS3SQL), sha256.Sum256([]byte(cliS3SQL)))
	client := cliS3Reader(func(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
		if aws.ToString(in.Bucket) != "fixture-bucket" {
			t.Error("unexpected S3 bucket")
			return nil, fmt.Errorf("unexpected S3 bucket")
		}
		var body string
		switch aws.ToString(in.Key) {
		case "releases/manifest.json":
			body = manifest
		case "releases/1_users.sql":
			body = cliS3SQL
		default:
			t.Errorf("unexpected S3 key: %s", aws.ToString(in.Key))
			return nil, fmt.Errorf("unexpected S3 key")
		}
		return &s3.GetObjectOutput{ContentLength: aws.Int64(int64(len(body))), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return client, fmt.Sprintf("s3://fixture-bucket/releases/manifest.json#%x", sha256.Sum256([]byte(manifest)))
}

func runS3CLI(t *testing.T, client migrate.S3ObjectReader, args ...string) (string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	root, g := newRoot("test", &out, &stderr, envFunc(nil))
	g.s3Client = client
	root.SetArgs(args)
	err := root.ExecuteContext(t.Context())
	return out.String(), err
}

func TestS3SourceCLIUpAndIntegrity(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("wrong_digest=%t", corrupt), func(t *testing.T) {
			t.Chdir(t.TempDir())
			write(t, ".gomigrate.yaml", "migrations:\n  dir: ${UNSET_LOCAL_MIGRATIONS}\n")
			client, spec := cliS3Fixture(t)
			if corrupt {
				spec = strings.Split(spec, "#")[0] + "#" + strings.Repeat("0", 64)
			}
			out, err := runS3CLI(t, client, "--s3-source", spec, "--driver", "sqlite", "--dsn", "s3.db", "up")
			if corrupt {
				if err == nil {
					t.Fatal("wrong manifest digest was accepted")
				}
			} else if err != nil || !strings.Contains(out, "Applied 1 migration(s)") {
				t.Fatalf("up = %v\n%s", err, out)
			}
			db, err := sql.Open("sqlite", "s3.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			var count int
			query := "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='s3_users'"
			if corrupt {
				// No application table or migration history may be written on failure.
				query = "SELECT count(*) FROM sqlite_master WHERE type='table'"
			}
			if err := db.QueryRow(query).Scan(&count); err != nil {
				t.Fatal(err)
			}
			want := 1
			if corrupt {
				want = 0
			}
			if count != want {
				t.Fatalf("table count = %d, want %d", count, want)
			}
		})
	}
}

func TestS3SourceLintAndMCP(t *testing.T) {
	t.Chdir(t.TempDir())
	client, spec := cliS3Fixture(t)
	out, err := runS3CLI(t, client, "--s3-source", spec, "--driver", "postgres", "--output", "github", "lint")
	if err != nil || !strings.Contains(out, "file=1_users.sql,title=gomigrate index-not-concurrent") || strings.Contains(out, "migrations/") {
		t.Fatalf("no-DSN S3 lint = %v\n%s", err, out)
	}
	g := mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "sqlite", "GOMIGRATE_DSN": "${MISSING_DSN}"})
	g.s3Client = client
	src, err := g.parseS3Source(spec)
	if err != nil {
		t.Fatal(err)
	}
	g.selectS3Source(*src)
	cs := connectMCP(t, g)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("S3 MCP lint = %+v", env)
	}
	if env, failed := call(t, cs, "create_migration", map[string]any{"name": "forbidden", "up": "CREATE TABLE forbidden (id INT);"}); !failed || env.OK {
		t.Fatalf("S3 MCP create = %+v", env)
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("read-only commands changed local directory: %v, %d files", err, len(entries))
	}
}

func TestS3SourceFlagValidation(t *testing.T) {
	t.Chdir(t.TempDir())
	valid := "s3://fixture-bucket/releases/manifest.json#" + strings.Repeat("a", 64)
	for _, spec := range []string{"", "https://fixture-bucket/manifest.json#" + strings.Repeat("a", 64), "s3://user:secret@fixture-bucket/manifest.json#" + strings.Repeat("a", 64), "s3://fixture-bucket/manifest.json?token=secret#" + strings.Repeat("a", 64), "s3://fixture-bucket/../manifest.json#" + strings.Repeat("a", 64), "s3://fixture-bucket/manifest.json#abc", "s3://fixture-bucket/manifest.json?#" + strings.Repeat("a", 64)} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), "test", []string{"--s3-source=" + spec, "--driver", "sqlite", "lint"}, &out, &stderr, envFunc(nil))
		if code != ExitError || !strings.Contains(stderr.String(), "--s3-source") || strings.Contains(stderr.String()+out.String(), "secret") {
			t.Fatalf("source validation exit=%d stdout=%s stderr=%s", code, out.String(), stderr.String())
		}
	}
	for _, args := range [][]string{{"--dir", "local", "lint"}, {"--dir=", "lint"}, {"--github-source", "acme/catalog@" + cliGitHubCommit, "lint"}, {"init"}, {"create", "new_table"}} {
		args = append([]string{"--s3-source", valid, "--driver", "sqlite"}, args...)
		if _, err := run(t, nil, args...); err == nil {
			t.Fatalf("accepted incompatible source command: %v", args)
		}
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("invalid flags created files: %v, %d files", err, len(entries))
	}
}
