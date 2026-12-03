// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

func rqliteOperatorEnv(key string) (string, bool) {
	switch key {
	case config.EnvRQLiteDeploymentID:
		return "test-a", true
	case config.EnvRQLiteRestoreGeneration:
		return strings.Repeat("d", 64), true
	}
	return "", false
}

func TestRQLiteConnectionRejectsAmbiguousSettings(t *testing.T) {
	for _, db := range []config.Database{
		{Driver: "sqlite", DSN: "rqlite://example.invalid"},
		{Driver: "rqlite", DSN: "http://example.invalid"},
		{Driver: "rqlite", DSN: "https://secret-user:secret-password@example.invalid"},
		{Driver: "rqlite", DSN: "https://example.invalid", User: "secret-user"},
		{Driver: "rqlite", DSN: "https://example.invalid", Password: "secret-password"},
		{Driver: "rqlite", DSN: "https://example.invalid", User: "secret:user", Password: "secret-password"},
		{Driver: "rqlite", DSN: "rqlite://example.invalid", Name: "ignored"},
	} {
		_, _, err := openRQLiteClient(db, rqliteOperatorEnv)
		if !errors.Is(err, config.ErrRQLiteConfig) || strings.Contains(err.Error(), "secret") {
			t.Fatalf("expected redacted configuration error, got %v", err)
		}
	}
	db := config.Database{Driver: "rqlite", DSN: "rqlite://example.invalid"}
	if _, _, err := openRQLiteClient(db, func(string) (string, bool) { return "", false }); !errors.Is(err, config.ErrRQLiteConfig) {
		t.Fatalf("missing external target accepted: %v", err)
	}
	if _, _, err := openRQLiteClient(db, rqliteOperatorEnv); err != nil {
		t.Fatal(err)
	}
}

func TestRQLiteBasicAuthStaysOnConfiguredEndpoint(t *testing.T) {
	var calls atomic.Int32
	t.Log("go-migrate: opening test-owned loopback redirect server; close after request")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		user, password, ok := r.BasicAuth()
		if r.URL.Path != "/db/query" || !ok || user != "operator" || password != "secret-password" {
			t.Error("unexpected request path or credentials")
		}
		http.Redirect(w, r, "/elsewhere?secret-location", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)
	db := config.Database{Driver: "rqlite", DSN: server.URL, User: "operator", Password: "secret-password"}
	client, _, err := openRQLiteClient(db, rqliteOperatorEnv)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.InspectTable(t.Context(), "events")
	if err == nil || strings.Contains(err.Error(), "secret") || calls.Load() != 1 {
		t.Fatalf("expected a single authenticated request and redacted redirect failure: calls=%d err=%v", calls.Load(), err)
	}
}
