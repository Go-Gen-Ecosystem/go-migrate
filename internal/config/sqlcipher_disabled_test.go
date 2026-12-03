//go:build !cgo || !libsqlite3

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/sqlcipher"
)

func TestSQLCipherUnsupportedBuildNeverCreatesPlaintext(t *testing.T) {
	t.Logf("project=go-migrate owner=%s resource=planned private temporary directory; expected database remains absent; termination=testing cleanup", t.Name())
	dir := t.TempDir()
	t.Logf("project=go-migrate owner=%s resource=%s; termination=testing cleanup", t.Name(), dir)
	path := filepath.Join(dir, "must-not-create.db")
	key := strings.Repeat("c", 64)
	db := Database{Driver: SQLCipherDriver, DSN: path}
	if err := db.resolve(Overrides{}, true, env(map[string]string{EnvSQLCipherKey: key}), ForConnection); err != nil {
		t.Fatal(err)
	}
	conn, name, endpoint, err := OpenWithEndpoint(t.Context(), db)
	if conn != nil {
		_ = conn.Close()
		t.Fatal("unsupported cipher build opened a pool")
	}
	if !errors.Is(err, sqlcipher.ErrUnsupported) || name != "" || endpoint != "" || strings.Contains(err.Error(), key) || strings.Contains(err.Error(), path) {
		t.Fatalf("unsupported selector lost redacted failure: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("unsupported cipher selector created a plaintext file: %v", err)
	}
}
