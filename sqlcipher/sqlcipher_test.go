// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package sqlcipher_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/sqlcipher"
	_ "modernc.org/sqlite"
)

func ownedDirectory(t *testing.T) string {
	t.Helper()
	path := t.TempDir()
	t.Logf("project=go-migrate owner=%s resource=%s termination=test completion; testing.TempDir owns cleanup", t.Name(), path)
	return path
}

func TestOpenRejectsUntrustedConfigurationBeforeCreatingFiles(t *testing.T) {
	directory := ownedDirectory(t)
	filename := filepath.Join(directory, "private-target.db")
	key := strings.Repeat("ab", 32)
	for _, tc := range []struct{ path, key string }{
		{filename, ""}, {filename, strings.Repeat("0", 63)}, {filename, strings.Repeat("0", 65)}, {filename, strings.Repeat("z", 64)},
		{"", key}, {":memory:", key}, {"file:" + filename, key}, {filename + "?key=private-secret", key}, {filename + "#private-secret", key},
		{"https://private-secret/target", key}, {"custom:private-secret", key}, {"//private-secret/share/target.db", key}, {`\\private-secret\share\target.db`, key}, {filename + "\x00", key}, {`/\\host/share.db`, key},
	} {
		db, err := sqlcipher.Open(t.Context(), tc.path, tc.key)
		if db != nil {
			_ = db.Close()
			t.Fatal("invalid configuration returned a pool")
		}
		if !errors.Is(err, sqlcipher.ErrInvalidConfig) || strings.Contains(err.Error(), "private-secret") || strings.Contains(err.Error(), filename) || strings.Contains(err.Error(), key) {
			t.Fatalf("invalid configuration lacked redacted identity: %v", err)
		}
	}
	if _, err := os.Stat(filename); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid configuration touched the target file")
	}
}

func TestOpenPreservesCancellationAndRejectsForeignPool(t *testing.T) {
	filename := filepath.Join(ownedDirectory(t), "private-cancel.db")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if db, err := sqlcipher.Open(ctx, filename, strings.Repeat("ab", 32)); db != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled open=%v", err)
	}
	var missingContext context.Context
	if db, err := sqlcipher.Open(missingContext, filename, strings.Repeat("ab", 32)); db != nil || !errors.Is(err, sqlcipher.ErrInvalidConfig) {
		t.Fatalf("nil context=%v", err)
	}
	if _, err := os.Stat(filename); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("canceled open touched the target file")
	}
	if sqlcipher.IsPool(nil) {
		t.Fatal("nil pool claimed encrypted provenance")
	}
	plain, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Close() })
	if sqlcipher.IsPool(plain) {
		t.Fatal("ordinary SQLite pool claimed encrypted provenance")
	}
}
