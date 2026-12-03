// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/sqlcipher"
)

func TestSQLCipherSelectorRequiresVerifiedPool(t *testing.T) {
	plain := openDB(t)
	if _, err := New(plain, " SQLCipher ", WithFS(lifecycle)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("unverified pool: %v", err)
	}
}

func TestSQLCipherNativeConformance(t *testing.T) {
	if os.Getenv("GOMIGRATE_TEST_SQLCIPHER_NATIVE") != "1" {
		t.Skip("enable with a SQLCipher-linked CGO build")
	}
	tg := targets()[0]
	tg.dialect = "sqlcipher"
	tg.open = func(t *testing.T) *sql.DB {
		t.Helper()
		var material [32]byte
		if _, err := rand.Read(material[:]); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "encrypted.db")
		t.Logf("go-migrate/%s owns %s until the pool closes and testing removes its directory", t.Name(), path)
		db, err := sqlcipher.Open(t.Context(), path, hex.EncodeToString(material[:]))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		})
		return db
	}
	conformSQLiteVariant(t, tg)
}

func TestSQLCipherNativeRefusesExistingPlaintext(t *testing.T) {
	if os.Getenv("GOMIGRATE_TEST_SQLCIPHER_NATIVE") != "1" {
		t.Skip("enable with a SQLCipher-linked CGO build")
	}
	path := filepath.Join(t.TempDir(), "plain.db")
	plain, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plain.ExecContext(t.Context(), "CREATE TABLE preexisting (id INTEGER PRIMARY KEY)"); err != nil {
		_ = plain.Close()
		t.Fatal(err)
	}
	if err := plain.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil || !bytes.HasPrefix(before, []byte("SQLite format 3\x00")) {
		t.Fatal("fixture did not produce a plaintext SQLite file")
	}
	db, err := sqlcipher.Open(t.Context(), path, strings.Repeat("a1", 32))
	if db != nil {
		_ = db.Close()
		t.Fatal("SQLCipher accepted a plaintext database")
	}
	if !errors.Is(err, sqlcipher.ErrKeyDenied) {
		t.Fatalf("expected a redacted database/key mismatch, got %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("refused open changed the plaintext file")
	}
}
