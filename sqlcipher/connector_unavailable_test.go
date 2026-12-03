//go:build !cgo || !libsqlite3

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package sqlcipher_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/sqlcipher"
)

func TestUnavailableBuildNeverCreatesTarget(t *testing.T) {
	filename := filepath.Join(ownedDirectory(t), "must-not-exist.db")
	db, err := sqlcipher.Open(t.Context(), filename, strings.Repeat("ab", 32))
	if db != nil {
		_ = db.Close()
		t.Fatal("unavailable build opened a target pool")
	}
	if !errors.Is(err, sqlcipher.ErrUnsupported) || strings.Contains(err.Error(), filename) {
		t.Fatalf("unsupported build error=%v", err)
	}
	if _, err := os.Stat(filename); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unavailable build created a plaintext or empty target")
	}
}
