//go:build cgo && libsqlite3

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package sqlcipher_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-gen-ecosystem/go-migrate/sqlcipher"
)

func TestNativeCipherPoolAndOfficialShell(t *testing.T) {
	if os.Getenv("GOMIGRATE_TEST_SQLCIPHER_NATIVE") != "1" {
		t.Skip("set GOMIGRATE_TEST_SQLCIPHER_NATIVE=1 for the pinned external SQLCipher SDK")
	}
	shell := os.Getenv("GOMIGRATE_TEST_SQLCIPHER_SHELL")
	if shell == "" {
		t.Fatal("positive native conformance requires GOMIGRATE_TEST_SQLCIPHER_SHELL from the pinned SDK")
	}
	filename := filepath.Join(ownedDirectory(t), "private-encrypted.db")
	key := strings.Repeat("A1", 32)
	db, err := sqlcipher.Open(t.Context(), filename, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if !sqlcipher.IsPool(db) {
		t.Fatal("encrypted connector lost its pool identity")
	}
	for _, rendering := range []string{fmt.Sprintf("%v", db.Driver()), fmt.Sprintf("%+v", db.Driver()), fmt.Sprintf("%#v", db.Driver())} {
		if strings.Contains(rendering, key) || strings.Contains(rendering, filename) || strings.Contains(rendering, "key=") {
			t.Fatal("exposed driver disclosed key or target")
		}
	}
	unrelated := filepath.Join(filepath.Dir(filename), "untrusted-driver-open.db")
	if conn, err := db.Driver().Open(unrelated + "?key=" + key); conn != nil || err == nil {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatal("exposed driver accepted an unkeyed or caller-defined open")
	}
	if _, err := os.Stat(unrelated); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("exposed driver created a target")
	}
	db.SetMaxOpenConns(2)
	first, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	second, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close() }()
	for _, conn := range []*sql.Conn{first, second} {
		var status, busy int
		if err := conn.QueryRowContext(t.Context(), "PRAGMA cipher_status").Scan(&status); err != nil || status != 1 {
			t.Fatal("physical pooled connection was not verified as encrypted")
		}
		if err := conn.QueryRowContext(t.Context(), "PRAGMA busy_timeout").Scan(&busy); err != nil || busy != 10000 {
			t.Fatal("physical pooled connection lost the required busy timeout")
		}
	}
	if _, err := first.ExecContext(t.Context(), "CREATE TABLE proof (id INTEGER PRIMARY KEY, value TEXT NOT NULL); INSERT INTO proof VALUES (1,'cipher-proof')"); err != nil {
		t.Fatal("keyed write failed")
	}
	_ = first.Close()
	_ = second.Close()
	if err := db.Close(); err != nil {
		t.Fatal("close encrypted pool failed")
	}
	data, err := os.ReadFile(filename)
	if err != nil || len(data) < 16 || bytes.HasPrefix(data, []byte("SQLite format 3\x00")) {
		t.Fatal("native fixture did not produce encrypted file bytes")
	}
	wrong, err := sqlcipher.Open(t.Context(), filename, strings.Repeat("b2", 32))
	if wrong != nil {
		_ = wrong.Close()
		t.Fatal("wrong key returned a pool")
	}
	if !errors.Is(err, sqlcipher.ErrKeyDenied) || strings.Contains(err.Error(), filename) || strings.Contains(err.Error(), key) {
		t.Fatal("wrong-key failure lacked sanitized denied identity")
	}
	reopened, err := sqlcipher.Open(t.Context(), filename, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	var value string
	if err := reopened.QueryRowContext(t.Context(), "SELECT value FROM proof WHERE id=1").Scan(&value); err != nil || value != "cipher-proof" {
		t.Fatal("encrypted reopen lost the independent row")
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-batch", filename)
	cmd.Stdin = strings.NewReader(`PRAGMA key = "x'` + strings.ToLower(key) + `'"; SELECT value FROM proof WHERE id=1;`)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	started := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal("pinned official SQLCipher shell could not start")
	}
	t.Logf("project=go-migrate owner=%s shellPID=%d started=%s fixture=%s termination=stdin batch EOF or context deadline; CommandContext and Wait own teardown", t.Name(), cmd.Process.Pid, started.Format(time.RFC3339Nano), filename)
	err = cmd.Wait()
	if err != nil || !strings.Contains(output.String(), "cipher-proof") {
		t.Fatal("pinned official SQLCipher shell could not independently read the raw-key database")
	}
}
