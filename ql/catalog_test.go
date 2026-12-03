// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package ql

import (
	"errors"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func TestCatalogPreservesQLTableIdentityAndTypes(t *testing.T) {
	parse := func(input string) *Catalog {
		t.Helper()
		c, err := ParseCatalog(fstest.MapFS{
			"001_accounts.up.sql":   {Data: []byte(input)},
			"001_accounts.down.sql": {Data: []byte("DROP TABLE Accounts")},
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := parse("// initial table\nCREATE TABLE Accounts (UserID int NOT NULL, Payload blob, Active bool);")
	const expected = "CREATE TABLE Accounts (UserID int64 NOT NULL, Payload blob, Active bool)"
	if got := c.entries[0].up.RenderUnquoted(); got != expected {
		t.Fatalf("compiled %q, want %q", got, expected)
	}
	m := c.Migrations()[0]
	if m.Version != "1" || !m.Reversible || len(m.Checksum) != 64 || parse(expected).Migrations()[0].Checksum != m.Checksum {
		t.Fatalf("inconsistent catalog metadata: %+v", m)
	}
	if parse("CREATE TABLE Accounts (UserId int NOT NULL, Payload blob, Active bool)").Migrations()[0].Checksum == m.Checksum {
		t.Fatal("case-sensitive column rename retained checksum")
	}
	_, err := ParseCatalog(fstest.MapFS{
		"1_a.up.sql":   {Data: []byte(expected)},
		"1_a.down.sql": {Data: []byte("DROP TABLE accounts")},
	})
	if !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("rollback of another table: %v", err)
	}
}

func TestCatalogRejectsOutsideQLTableGrammar(t *testing.T) {
	for _, src := range []string{
		"CREATE TABLE t (x int64 PRIMARY KEY)",
		"CREATE TABLE t (x int64 DEFAULT 42)",
		"CREATE TABLE t (x int8, x int16)",
		"CREATE TABLE t (x int); DROP TABLE t",
		"CREATE TABLE IF NOT EXISTS t (x string)",
		"CREATE TABLE __Table (x string)",
		"CREATE TABLE GoMigrATE_State (x string)",
		"CREATE TABLE t (commit int)",
		"CREATE TABLE \"t\" (x string)",
		"CREATE TABLE t (x VARCHAR)",
		"// +migrate Up\nCREATE TABLE t (x int)",
	} {
		if _, err := compileStatement([]byte(src)); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Errorf("admitted %q: %v", src, err)
		}
	}
}
