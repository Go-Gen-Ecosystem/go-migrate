// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/spanner"
)

const albums = "CREATE TABLE Albums (SingerId INT64 NOT NULL, AlbumId INT64, Title STRING(80), Cover BYTES(MAX)) PRIMARY KEY (SingerId, AlbumId DESC)"

func TestSpannerCatalogBindsVersionToGoogleSQL(t *testing.T) {
	files := fstest.MapFS{
		"nested/002.01_albums.up.sql":   {Data: []byte(albums)},
		"nested/002.01_albums.down.sql": {Data: []byte("drop table Albums;")},
		"10_tracks.up.sql":              {Data: []byte(strings.Replace(albums, "Albums", "Tracks", 1))},
		"0_artists.up.sql":              {Data: []byte(strings.Replace(albums, "Albums", "Artists", 1))},
	}
	catalog, err := spanner.ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	items := catalog.Migrations()
	versions := make([]string, len(items))
	for i, item := range items {
		versions[i] = item.Version
	}
	if !slices.Equal(versions, []string{"0", "2.1", "10"}) {
		t.Fatalf("version order = %v", versions)
	}
	up, err := catalog.Statement("02.001", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	sql, err := up.SQL()
	if err != nil {
		t.Fatal(err)
	}
	item := items[1]
	if item.Checksum != fmt.Sprintf("%x", sha256.Sum256([]byte(sql))) || !item.Reversible || !item.NoTx ||
		item.Source != "nested/002.01_albums.up.sql | nested/002.01_albums.down.sql" {
		t.Fatalf("metadata does not describe the reviewed SQL: %+v", item)
	}
	wantKey := []spanner.KeyPart{{Name: "SingerId"}, {Name: "AlbumId", Descending: true}}
	if up.Table != "Albums" || len(up.Columns) != 4 || !up.Columns[0].NotNull || up.Columns[1].NotNull ||
		up.Columns[2].Length != 80 || up.Columns[3].Length != -1 || !slices.Equal(up.PrimaryKey, wantKey) {
		t.Fatalf("compiled GoogleSQL = %+v", up)
	}
	down, err := catalog.Statement("2.1", migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	drop, err := down.SQL()
	if err != nil || drop != "DROP TABLE `Albums`" {
		t.Fatalf("Down SQL = %q, %v", drop, err)
	}

	items[1].Version = "999"
	up.Columns[0].Name = "Changed"
	up.PrimaryKey[0].Descending = true
	if _, err := up.SQL(); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("rendered an invalid caller-edited key: %v", err)
	}
	original, err := catalog.Statement("2.1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if original.Columns[0].Name != "SingerId" || original.PrimaryKey[0].Descending || catalog.Migrations()[1].Version != "2.1" {
		t.Fatal("mutating a caller's result changed the catalog")
	}
	for _, tc := range []struct {
		version string
		dir     migrate.Direction
		want    error
	}{
		{"2.1", migrate.Direction(17), migrate.ErrInvalidArgument},
		{"3.?", migrate.Up, migrate.ErrInvalidVersion},
		{"12", migrate.Up, migrate.ErrVersionNotFound},
		{"10", migrate.Down, migrate.ErrIrreversible},
	} {
		if _, err := catalog.Statement(tc.version, tc.dir); !errors.Is(err, tc.want) {
			t.Errorf("version %q, direction %d: got %v, want %v", tc.version, tc.dir, err, tc.want)
		}
	}
}

func TestSpannerCatalogChecksumTracksSchemaSemantics(t *testing.T) {
	checksum := func(sql string) string {
		t.Helper()
		catalog, err := spanner.ParseCatalog(fstest.MapFS{"1_albums.up.sql": {Data: []byte(sql)}})
		if err != nil {
			t.Fatal(err)
		}
		return catalog.Migrations()[0].Checksum
	}
	base := checksum(albums)
	equivalent := "/* release */ create table `Albums` (SingerId int64 not null, AlbumId int64, Title string(80), Cover bytes(max)) primary key (SingerId asc, AlbumId desc);"
	if checksum(equivalent) != base {
		t.Fatal("formatting, explicit ASC or quoting changed the checksum")
	}
	for _, change := range []struct{ from, to string }{
		{"Albums", "albums"},
		{"AlbumId INT64,", "AlbumId INT64 NOT NULL,"},
		{"STRING(80)", "STRING(81)"},
		{"BYTES(MAX)", "BYTES(4096)"},
		{"SingerId, AlbumId DESC", "SingerId, AlbumId"},
		{"SingerId, AlbumId DESC", "AlbumId DESC, SingerId"},
		{"Title STRING(80), Cover BYTES(MAX)", "Cover BYTES(MAX), Title STRING(80)"},
	} {
		if checksum(strings.Replace(albums, change.from, change.to, 1)) == base {
			t.Errorf("changing %q to %q preserved the checksum", change.from, change.to)
		}
	}
}

func TestSpannerCatalogRejectsUnsupportedMigrations(t *testing.T) {
	for _, sql := range []string{
		albums + "; DROP TABLE Albums",
		"CREATE TABLE IF NOT EXISTS Albums (Id INT64) PRIMARY KEY (Id)",
		"CREATE TABLE Albums (Id INT64, id INT64) PRIMARY KEY (Id)",
		"CREATE TABLE Albums (Id INT64) PRIMARY KEY (Missing)",
		"CREATE TABLE Albums (Id INT64) PRIMARY KEY (id)",
		"CREATE TABLE Albums (Id INT64) PRIMARY KEY (Id, Id DESC)",
		"CREATE TABLE GoMigrateControl (Id INT64) PRIMARY KEY (Id)",
		"CREATE TABLE gOmIgRaTe_History (Id INT64) PRIMARY KEY (Id)",
		"CREATE TABLE Albums (Id INT64 DEFAULT (1)) PRIMARY KEY (Id)",
		"CREATE TABLE Albums (Id INT64, Name STRING(0)) PRIMARY KEY (Id)",
		"CREATE TABLE Albums (Id INT64, CONSTRAINT Positive CHECK (Id > 0)) PRIMARY KEY (Id)",
		"CREATE TABLE Archive.Albums (Id INT64) PRIMARY KEY (Id)",
		"CREATE INDEX ByTitle ON Albums(Title)",
		"-- +migrate NoTransaction\n" + albums,
		"INSERT INTO Albums VALUES (1)",
	} {
		_, err := spanner.ParseCatalog(fstest.MapFS{"1_albums.up.sql": {Data: []byte(sql)}})
		if !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Errorf("accepted or misclassified %q: %v", sql, err)
		}
	}
	for _, tc := range []struct {
		path, sql string
		want      error
	}{
		{"2_again.up.sql", strings.Replace(albums, "Albums", "ALBUMS", 1), migrate.ErrInvalidArgument},
		{"1_albums.down.sql", "DROP TABLE Tracks", migrate.ErrInvalidArgument},
		{"1_albums.down.sql", "DROP TABLE albums", migrate.ErrInvalidArgument},
		{"1_albums.down.sql", albums, migrate.ErrInvalidArgument},
		{"01_again.up.sql", albums, migrate.ErrDuplicateVersion},
		{"2_tracks.down.sql", "DROP TABLE Tracks", migrate.ErrMissingUp},
		{"2_tracks.up.cql", albums, migrate.ErrInvalidArgument},
	} {
		_, err := spanner.ParseCatalog(fstest.MapFS{"1_albums.up.sql": {Data: []byte(albums)}, tc.path: {Data: []byte(tc.sql)}})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.path, err, tc.want)
		}
	}
}
