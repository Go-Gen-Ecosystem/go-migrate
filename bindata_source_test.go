// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func TestGoBindataMatchesLocalCatalogAndExecution(t *testing.T) {
	bodies := map[string]string{
		"2_first.sql":                           "-- +migrate Up\nCREATE TABLE bindata_items (id INTEGER);\n-- +migrate Down\nDROP TABLE bindata_items;",
		"nested/10_second.up.sql":               "INSERT INTO bindata_items VALUES (10);",
		"nested/10_second.down.sql":             "DELETE FROM bindata_items WHERE id = 10;",
		"afterMigrate.sql":                      "INSERT INTO bindata_items VALUES (20);",
		"afterMigrate/afterMigrate__nested.sql": "INSERT INTO bindata_items VALUES (0);",
	}
	producerNames := []string{
		"assets/sql/nested/10_second.up.sql", "assets/sql/.hidden/99_secret.sql",
		"assets/sql/afterMigrate.sql", "assets/sql/readme.txt", "assets/sql/nested/10_second.down.sql",
		"assets/other/1_unselected.sql", "assets/sqlite/1_sibling.sql", "assets/sql/2_first.sql",
		"assets/sql/afterMigrate/afterMigrate__nested.sql",
	}
	originalNames := slices.Clone(producerNames)
	wantOpened := []string{"assets/sql/2_first.sql", "assets/sql/afterMigrate/afterMigrate__nested.sql", "assets/sql/afterMigrate.sql", "assets/sql/nested/10_second.down.sql", "assets/sql/nested/10_second.up.sql"}
	var opened []string
	asset := func(name string) ([]byte, error) {
		opened = append(opened, name)
		for relative, body := range bodies {
			if name == "assets/sql/"+relative {
				return []byte(body), nil
			}
		}
		return nil, fmt.Errorf("unexpected asset read: %s", name)
	}
	localFS := files()
	for name, body := range bodies {
		localFS[name] = &fstest.MapFile{Data: []byte(body)}
	}
	db := openDB(t)
	local := newM(t, db, localFS)
	bound, err := New(db, "sqlite", WithGoBindata("assets/sql", func() []string { return producerNames }, asset))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(producerNames, originalNames) || !reflect.DeepEqual(opened, wantOpened) {
		t.Fatalf("producer names=%v, opened=%v; want untouched names and %v", producerNames, opened, wantOpened)
	}
	if !reflect.DeepEqual(bound.Migrations(), local.Migrations()) {
		t.Fatalf("bindata catalog=%+v, local=%+v", bound.Migrations(), local.Migrations())
	}
	for _, migration := range bound.Migrations() {
		if migration.Checksum == "" || migration.Source == "" {
			t.Fatalf("missing checksum/file provenance: %+v", migration)
		}
		for _, direction := range []Direction{Up, Down} {
			if !reflect.DeepEqual(bound.Statements(migration, direction), local.Statements(migration, direction)) {
				t.Fatalf("statements differ for %s %v", migration.Version, direction)
			}
		}
	}
	plan, id, err := bound.PlanWithID(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	localPlan, localID, err := local.PlanWithID(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plan, localPlan) || id != localID {
		t.Fatalf("bindata plan/id=%v/%s, local=%v/%s", plan, id, localPlan, localID)
	}

	// Reverse the producer's enumeration and prove the same catalog and asset
	// access order without changing the producer-owned slice during construction.
	slices.Reverse(producerNames)
	reversedNames := slices.Clone(producerNames)
	opened = nil
	reversed, err := New(db, "sqlite", WithGoBindata("assets/sql", func() []string { return producerNames }, asset))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(producerNames, reversedNames) || !reflect.DeepEqual(opened, wantOpened) || !reflect.DeepEqual(reversed.Migrations(), bound.Migrations()) {
		t.Fatalf("reversed enumeration changed catalog or producer slice; opened=%v", opened)
	}
	result, err := bound.Up(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	eq(t, versions(result), []string{"2", "10"})
	var sum int
	if err := db.QueryRowContext(t.Context(), "SELECT SUM(id) FROM bindata_items").Scan(&sum); err != nil || sum != 30 {
		t.Fatalf("migration/callback execution=%d, %v", sum, err)
	}
	if !reflect.DeepEqual(opened, wantOpened) {
		t.Fatal("execution reopened compiled assets")
	}
}

func TestGoBindataRejectsAmbiguousPathsBeforeAsset(t *testing.T) {
	for _, tc := range []struct {
		name, dir string
		names     []string
	}{
		{name: "backslash directory", dir: `sql\nested`, names: []string{`sql\nested/1_a.sql`}},
		{name: "backslash selected path", dir: "sql", names: []string{`sql/nested\1_a.sql`}},
		{name: "directory is also an asset", dir: "sql", names: []string{"sql", "sql/1_a.sql"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened := 0
			_, err := New(openDB(t), "sqlite", WithGoBindata(tc.dir, func() []string { return tc.names }, func(name string) ([]byte, error) {
				opened++
				// Generated Asset functions normalize backslashes, which could
				// otherwise alias a different slash-separated bundle entry.
				if strings.ReplaceAll(name, `\`, "/") != "sql/nested/1_a.sql" {
					return nil, fs.ErrNotExist
				}
				return []byte("SELECT 1;"), nil
			}))
			if !errors.Is(err, fs.ErrInvalid) || opened != 0 {
				t.Fatalf("ambiguous path error=%v, asset opens=%d", err, opened)
			}
		})
	}
}

func TestGoBindataLastSourceWins(t *testing.T) {
	var namesCalls, assetCalls int
	option := WithGoBindata("", func() []string { namesCalls++; return []string{"1_bound.sql"} }, func(string) ([]byte, error) { assetCalls++; return []byte("SELECT 1;"), nil })
	local := WithFS(files("2_local.sql", "SELECT 2;"))
	m, err := New(openDB(t), "sqlite", option, local)
	if err != nil {
		t.Fatal(err)
	}
	if namesCalls != 0 || assetCalls != 0 || len(m.Migrations()) != 1 || m.Migrations()[0].Version != "2" {
		t.Fatalf("overridden bindata invoked callbacks or selected wrong source: names=%d assets=%d catalog=%+v", namesCalls, assetCalls, m.Migrations())
	}
	m, err = New(openDB(t), "sqlite", local, option)
	if err != nil {
		t.Fatal(err)
	}
	if namesCalls != 1 || assetCalls != 1 || len(m.Migrations()) != 1 || m.Migrations()[0].Version != "1" {
		t.Fatalf("root bindata was not the selected source: names=%d assets=%d catalog=%+v", namesCalls, assetCalls, m.Migrations())
	}
	if _, err := New(openDB(t), "sqlite", WithGoBindata("", nil, nil), local); err != nil {
		t.Fatalf("overridden invalid callbacks failed: %v", err)
	}
}

func TestGoBindataRejectsInvalidCatalogs(t *testing.T) {
	assetFailure := errors.New("bindata asset fixture failure")
	for _, tc := range []struct {
		name, dir string
		names     func() []string
		asset     func(string) ([]byte, error)
		want      error
	}{
		{name: "nil names", asset: func(string) ([]byte, error) { return []byte("SELECT 1;"), nil }},
		{name: "nil asset", names: func() []string { return []string{"1_a.sql"} }},
		{name: "unsafe directory", dir: "../sql", names: func() []string { return []string{"sql/1_a.sql"} }},
		{name: "missing directory", dir: "missing", names: func() []string { return []string{"sql/1_a.sql"} }, want: fs.ErrNotExist},
		{name: "unsafe selected name", dir: "sql", names: func() []string { return []string{"sql/../1_a.sql"} }},
		{name: "duplicate name", dir: "sql", names: func() []string { return []string{"sql/1_a.sql", "sql/1_a.sql"} }},
		{name: "file directory collision", dir: "sql", names: func() []string { return []string{"sql/1_a.sql", "sql/1_a.sql/2_b.sql"} }},
		{name: "duplicate migration version", dir: "sql", names: func() []string { return []string{"sql/1_a.sql", "sql/001_b.sql"} }, want: ErrDuplicateVersion},
		{name: "asset failure", dir: "sql", names: func() []string { return []string{"sql/1_a.sql"} }, asset: func(string) ([]byte, error) { return nil, assetFailure }, want: assetFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asset := tc.asset
			if asset == nil && tc.name != "nil asset" {
				asset = func(string) ([]byte, error) { return []byte("SELECT 1;"), nil }
			}
			db := openDB(t)
			_, err := New(db, "sqlite", WithGoBindata(tc.dir, tc.names, asset))
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("New error=%v, want %v", err, tc.want)
			}
			var tables int
			if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table'").Scan(&tables); err != nil || tables != 0 {
				t.Fatalf("invalid catalog wrote tables=%d, %v", tables, err)
			}
		})
	}
}
