//go:build !cgo

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSQLiteCGODisabledFailsWithoutFallbackOrFile(t *testing.T) {
	name := filepath.Join(t.TempDir(), "must-not-create.db")
	db, _, _, err := OpenWithEndpoint(t.Context(), Database{Driver: SQLiteCGODriver, DSN: name})
	if db != nil {
		_ = db.Close()
		t.Fatal("disabled native selector opened a pool")
	}
	if !errors.Is(err, ErrSQLiteCGODisabled) || !strings.Contains(err.Error(), "CGO_ENABLED=1") {
		t.Fatalf("disabled native selector error=%v", err)
	}
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatalf("disabled selector created a database: %v", err)
	}
}
