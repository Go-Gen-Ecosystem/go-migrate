// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func TestOwnershipSQLRequiresExactNamedCheckAndShape(t *testing.T) {
	const original = "CREATE TABLE Albums (Id INT64, Title STRING(80)) PRIMARY KEY (Id DESC)"
	files := fstest.MapFS{"1_albums.up.sql": {Data: []byte(original)}}
	catalog, err := ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	up, err := catalog.Statement("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	marker := markerFor("database", "epoch", 1, "1", catalog.Migrations()[0].Checksum)
	for _, other := range []string{
		markerFor("other", "epoch", 1, "1", catalog.Migrations()[0].Checksum),
		markerFor("database", "new-epoch", 1, "1", catalog.Migrations()[0].Checksum),
		markerFor("database", "epoch", 2, "1", catalog.Migrations()[0].Checksum),
		markerFor("database", "epoch", 1, "2", catalog.Migrations()[0].Checksum),
		markerFor("database", "epoch", 1, "1", "another checksum"),
	} {
		if other == marker {
			t.Fatal("two installations shared a marker")
		}
	}
	if catalog.mode != Marked || Marked.warning() == "" {
		t.Fatal("default ownership or warning missing")
	}
	sql, err := createSQL(up, catalog.mode, marker)
	if err != nil {
		t.Fatal(err)
	}
	// GetDatabaseDdl retains the CHECK while reformatting identifiers, clause
	// whitespace and the redundant final comma in column declarations.
	observed := "CREATE TABLE Albums ( Id INT64, Title STRING(80), CONSTRAINT " + marker + " CHECK((Id IS NULL) OR (Id IS NOT NULL)), ) PRIMARY KEY(Id DESC)"
	if err := verifyTableDefinition(observed, sql, marker); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []string{
		original,
		strings.Replace(observed, marker, markerFor("another", "epoch", 1, "1", "digest"), 1),
		strings.Replace(observed, "Id IS NOT NULL", "Title IS NOT NULL", 1),
		strings.Replace(observed, " OR ", " AND ", 1),
		strings.Replace(observed, "Id IS NULL", "Id IS NOT NULL", 1),
		strings.Replace(observed, "STRING(80)", "STRING(81)", 1),
		strings.Replace(observed, "Id DESC", "Id ASC", 1),
		strings.Replace(observed, "Albums", "albums", 1),
	} {
		if err := verifyTableDefinition(changed, sql, marker); !errors.Is(err, ErrTableEvidence) {
			t.Errorf("accepted altered table: %s", changed)
		}
	}
}

func TestOwnershipPreservesAuthoredSQLAndSharesCatalogChecksum(t *testing.T) {
	const original = "/* format; retained */\ncreate table `Albums` (Id int64) primary key (Id) ; -- trailing; comment\n"
	files := fstest.MapFS{"1_albums.up.sql": {Data: []byte(original)}}
	marked, err := ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	preserved, err := ParseCatalogWithMode(files, PreserveDDL)
	if err != nil {
		t.Fatal(err)
	}
	if marked.Migrations()[0].Checksum != preserved.Migrations()[0].Checksum {
		t.Fatal("ownership mode altered the source checksum")
	}
	up, err := preserved.Statement("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	sql, err := createSQL(up, preserved.mode, "")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(original, " ; --", "  --", 1)
	if sql != want || !strings.Contains(PreserveDDL.warning(), "Automatic rollback is disabled") {
		t.Fatalf("preserved SQL %q, warning %q", sql, PreserveDDL.warning())
	}
	if err := verifyTableDefinition("CREATE TABLE Albums (Id INT64) PRIMARY KEY (Id)", sql, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseCatalogWithMode(files, OwnershipMode("unknown")); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
}

func TestOwnershipRefusesAmbiguousCatalogAndIndependentDependencies(t *testing.T) {
	const table = "CREATE TABLE Albums (Id INT64) PRIMARY KEY (Id)"
	plain := []string{table, "CREATE TABLE Other (Id INT64) PRIMARY KEY (Id)", "CREATE INDEX IX ON Other (Id)",
		"CREATE VIEW OtherView SQL SECURITY INVOKER AS SELECT Id FROM Other"}
	actual, ok, err := findTableDDL(plain, "Albums")
	if err != nil || !ok || actual != table {
		t.Fatalf("found=%t ddl=%q err=%v", ok, actual, err)
	}
	if err := checkDropDependencies(plain, "Albums"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := findTableDDL(plain, "albums"); !errors.Is(err, ErrTableEvidence) {
		t.Fatal("ambiguous case accepted")
	}
	for _, extra := range []string{
		"CREATE INDEX ById ON Albums(Id)",
		"CREATE CHANGE STREAM AllChanges FOR ALL",
		"CREATE CHANGE STREAM AlbumChanges FOR Albums",
		"CREATE TABLE Tracks (Id INT64, FOREIGN KEY (Id) REFERENCES Albums(Id)) PRIMARY KEY(Id)",
		"CREATE TABLE Tracks (Id INT64) PRIMARY KEY(Id), INTERLEAVE IN PARENT Albums",
		"CREATE VIEW AlbumView SQL SECURITY INVOKER AS SELECT Id FROM Albums",
	} {
		ddl := []string{table, extra}
		if err := checkDropDependencies(ddl, "Albums"); !errors.Is(err, ErrTableEvidence) {
			t.Errorf("approved DROP with %q", extra)
		}
	}
}
