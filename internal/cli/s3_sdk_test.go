// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// This exercises Run's production source composition, including AWS config,
// signing, endpoint resolution and GetObject deserialization. No client or
// transport is injected into the CLI or SDK.
func TestS3SourceSDKCLIUpAndIntegrity(t *testing.T) {
	const migration = "-- +migrate Up\nCREATE TABLE s3_users (id INTEGER PRIMARY KEY);\n-- +migrate Down\nDROP TABLE s3_users;\n"
	const accessKey = "AKIAFIXTUREONLY123456"
	const secretKey = "fixture-secret-never-use-for-real-aws"
	const sessionToken = "fixture-session-token"
	const rawError = "fixture-private-backend-error"
	for _, mode := range []string{"valid", "same-size SQL tamper", "manifest substitution", "backend error"} {
		t.Run(mode, func(t *testing.T) {
			t.Chdir(t.TempDir())
			manifest, err := json.Marshal([]map[string]any{{
				"path": "1_users.sql", "size": len(migration), "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(migration))),
			}})
			if err != nil {
				t.Fatal(err)
			}
			pinnedDigest := fmt.Sprintf("%x", sha256.Sum256(manifest))
			var mu sync.Mutex
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests = append(requests, r.Method+" "+r.URL.EscapedPath())
				mu.Unlock()
				query := r.URL.Query()
				if r.Method != http.MethodGet || (r.URL.RawQuery != "" && (len(query) != 1 || len(query["x-id"]) != 1 || query.Get("x-id") != "GetObject")) {
					t.Errorf("only GetObject GET allowed: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				auth := r.Header.Get("Authorization")
				if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential="+accessKey+"/") ||
					!strings.Contains(auth, "/us-east-1/s3/aws4_request, SignedHeaders=") ||
					!strings.Contains(auth, ", Signature=") || r.Header.Get("X-Amz-Date") == "" ||
					r.Header.Get("X-Amz-Security-Token") != sessionToken {
					t.Error("GetObject did not carry SigV4 authorization using the explicit environment credentials and region")
				}
				switch r.URL.Path {
				case "/fixture-bucket/path/manifest.json":
					if mode == "backend error" {
						w.Header().Set("Content-Type", "application/xml")
						w.WriteHeader(http.StatusForbidden)
						_, _ = fmt.Fprintf(w, "<Error><Code>AccessDenied</Code><Message>%s %s %s</Message></Error>", rawError, accessKey, sessionToken)
						return
					}
					body := manifest
					if mode == "manifest substitution" {
						body = bytes.ReplaceAll(body, []byte("1_users.sql"), []byte("1_other.sql"))
					}
					_, _ = w.Write(body)
				case "/fixture-bucket/path/1_users.sql":
					body := migration
					if mode == "same-size SQL tamper" {
						body = strings.ReplaceAll(body, "s3_users", "s3_other")
						if len(body) != len(migration) {
							t.Error("tamper fixture must preserve the declared byte size")
						}
					}
					_, _ = fmt.Fprint(w, body)
				default:
					t.Errorf("unexpected S3 path: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			// Isolate the actual AWS SDK process environment from developer profiles,
			// metadata, container credentials and any configured endpoint override.
			for name, value := range map[string]string{
				"AWS_ACCESS_KEY_ID": accessKey, "AWS_SECRET_ACCESS_KEY": secretKey,
				"AWS_SESSION_TOKEN": sessionToken, "AWS_REGION": "us-east-1", "AWS_DEFAULT_REGION": "us-east-1",
				"AWS_SHARED_CREDENTIALS_FILE": os.DevNull, "AWS_CONFIG_FILE": os.DevNull,
				"AWS_PROFILE": "", "AWS_DEFAULT_PROFILE": "", "AWS_EC2_METADATA_DISABLED": "true",
				"AWS_WEB_IDENTITY_TOKEN_FILE": "", "AWS_ROLE_ARN": "", "AWS_ROLE_SESSION_NAME": "",
				"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "", "AWS_CONTAINER_CREDENTIALS_FULL_URI": "",
				"AWS_CONTAINER_AUTHORIZATION_TOKEN": "", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": "",
				"AWS_ENDPOINT_URL": "", "AWS_ENDPOINT_URL_S3": server.URL,
				"AWS_IGNORE_CONFIGURED_ENDPOINT_URLS": "false", "AWS_MAX_ATTEMPTS": "1",
			} {
				t.Setenv(name, value)
			}
			var out, stderr bytes.Buffer
			code := Run(t.Context(), "test", []string{
				"--s3-source", "s3://fixture-bucket/path/manifest.json#" + pinnedDigest,
				"--driver", "sqlite", "--dsn", "s3.db", "up",
			}, &out, &stderr, envFunc(nil))
			if mode == "valid" {
				if code != ExitOK || !strings.Contains(out.String(), "Applied 1 migration(s)") {
					t.Fatalf("S3 SDK up exit = %d; stdout=%s; stderr=%s", code, &out, &stderr)
				}
			} else if code != ExitError {
				t.Fatalf("untrusted S3 content accepted: exit=%d; stdout=%s; stderr=%s", code, &out, &stderr)
			}
			for _, sensitive := range []string{accessKey, secretKey, sessionToken, rawError, "AWS4-HMAC-SHA256", "Signature=", server.URL} {
				if strings.Contains(out.String()+stderr.String(), sensitive) {
					t.Fatalf("CLI exposed credentials or raw SDK/backend details containing %q", sensitive)
				}
			}
			wantRequests := []string{"GET /fixture-bucket/path/manifest.json"}
			if mode == "valid" || mode == "same-size SQL tamper" {
				wantRequests = append(wantRequests, "GET /fixture-bucket/path/1_users.sql")
			}
			mu.Lock()
			gotRequests := append([]string(nil), requests...)
			mu.Unlock()
			if !reflect.DeepEqual(gotRequests, wantRequests) {
				t.Fatalf("S3 requests = %v, want %v", gotRequests, wantRequests)
			}
			db, err := sql.Open("sqlite", "s3.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			var count int
			if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('s3_users','s3_other')").Scan(&count); err != nil {
				t.Fatal(err)
			}
			wantCount := 0
			if mode == "valid" {
				wantCount = 1
			}
			if count != wantCount {
				t.Fatalf("applied SQLite table count = %d, want %d", count, wantCount)
			}
		})
	}
}
