// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

const cloudCreate = "CREATE TABLE accounts (id UInt64, name Nullable(String)) ENGINE = MergeTree ORDER BY id"
const cloudDrop = "DROP TABLE accounts SYNC"

func TestCloudCatalogCompilesBothDirectionsAndOptionalScope(t *testing.T) {
	for _, tc := range []struct {
		name, database, up, down, wantUp, wantDown string
	}{
		{"selected database", "app", cloudCreate, cloudDrop,
			"CREATE TABLE `app`.`accounts` (id UInt64, name Nullable(String)) ENGINE = MergeTree ORDER BY id", "DROP TABLE `app`.`accounts` SYNC"},
		{"offline unqualified", "", cloudCreate, cloudDrop,
			"CREATE TABLE `accounts` (id UInt64, name Nullable(String)) ENGINE = MergeTree ORDER BY id", "DROP TABLE `accounts` SYNC"},
		{"inferred database", "", strings.Replace(cloudCreate, "TABLE accounts", "TABLE app.accounts", 1), cloudDrop,
			"CREATE TABLE `app`.`accounts` (id UInt64, name Nullable(String)) ENGINE = MergeTree ORDER BY id", "DROP TABLE `app`.`accounts` SYNC"},
		{"quoted identifiers", "app", "CREATE TABLE `app`.`accounts` (`id` UInt64) ENGINE=MergeTree() ORDER BY (`id`)", "DROP TABLE `app`.`accounts`",
			"CREATE TABLE `app`.`accounts` (`id` UInt64) ENGINE=MergeTree() ORDER BY (`id`)", "DROP TABLE `app`.`accounts`"},
		{"optional rollback", "app", cloudCreate, "",
			"CREATE TABLE `app`.`accounts` (id UInt64, name Nullable(String)) ENGINE = MergeTree ORDER BY id", ""},
		{"drop up create down", "app", cloudDrop, cloudCreate,
			"DROP TABLE `app`.`accounts` SYNC", "CREATE TABLE `app`.`accounts` (id UInt64, name Nullable(String)) ENGINE = MergeTree ORDER BY id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fsys := validationFiles(tc.up+"; -- harmless ON CLUSTER mention", tc.down)
			if err := ValidateCloudCatalog(fsys, tc.database); err != nil {
				t.Fatal(err)
			}
			compiled, err := loadCloudCatalog(fsys, tc.database)
			if err != nil || len(compiled) != 1 || compiled[0].version != "1" || compiled[0].up != tc.wantUp || compiled[0].down != tc.wantDown {
				t.Fatalf("compiled Cloud catalog = %+v, %v", compiled, err)
			}
			parsed, err := source.LoadAll(fsys, chLexical)
			if err != nil || compiled[0].checksum != parsed.Files[0].Checksum {
				t.Fatalf("Cloud changed shared checksum semantics: %v", err)
			}
		})
	}
	if err := ValidateCloudCatalog(fstest.MapFS{}, ""); err != nil {
		t.Fatalf("empty offline catalog = %v", err)
	}
	if err := ValidateCloudCatalog(nil, ""); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("nil Cloud catalog = %v", err)
	}
}

func TestCloudCatalogRejectsWrongProfileScopeAndSyntax(t *testing.T) {
	for _, tc := range []struct {
		name, database, up, down string
	}{
		{"distributed create", "app", sampleCreate, cloudDrop},
		{"distributed rollback", "app", cloudCreate, sampleDrop},
		{"wrong configured database", "app", strings.Replace(cloudCreate, "TABLE accounts", "TABLE other.accounts", 1), cloudDrop},
		{"mixed inferred database", "", strings.Replace(cloudCreate, "TABLE accounts", "TABLE first.accounts", 1), "DROP TABLE second.accounts"},
		{"system selector", "system", cloudCreate, cloudDrop},
		{"information schema qualifier", "", "DROP TABLE information_schema.accounts", ""},
		{"invalid database selector", "private-bad-selector", cloudCreate, cloudDrop},
		{"protected create", "app", strings.Replace(cloudCreate, "accounts", "gomigrate_history", 1), ""},
		{"protected down", "app", cloudCreate, "DROP TABLE `app`.`GOMIGRATE_HISTORY`"},
		{"SharedMergeTree engine", "app", strings.Replace(cloudCreate, "MergeTree", "SharedMergeTree", 1), ""},
		{"ReplicatedMergeTree engine", "app", strings.Replace(cloudCreate, "MergeTree", "ReplicatedMergeTree", 1), ""},
		{"missing engine", "app", "CREATE TABLE accounts (id UInt64) ORDER BY id", ""},
		{"external engine", "app", "CREATE TABLE accounts (id UInt64) ENGINE=KeeperMap('/private-payload') PRIMARY KEY id", ""},
		{"SQL settings", "app", cloudCreate + " SETTINGS log_comment='private-payload'", ""},
		{"column expression", "app", strings.Replace(cloudCreate, "id UInt64", "id UInt64 DEFAULT 42", 1), ""},
		{"AS SELECT", "app", cloudCreate + " AS SELECT * FROM other.accounts", ""},
		{"conditional create", "app", strings.Replace(cloudCreate, "TABLE ", "TABLE IF NOT EXISTS ", 1), ""},
		{"conditional rollback", "app", cloudCreate, "DROP TABLE IF EXISTS accounts"},
		{"database DDL", "app", "DROP DATABASE app", ""},
		{"unverified mutation", "app", "ALTER TABLE accounts UPDATE name='private-payload' WHERE id=1", ""},
		{"multiple up", "app", cloudCreate + "; " + cloudDrop, ""},
		{"multiple down", "app", cloudCreate, cloudDrop + "; " + cloudDrop},
		{"concatenated keywords", "app", strings.Replace(cloudCreate, "CREATE TABLE ", "CREATE TABLE", 1), ""},
		{"concatenated engine order", "app", strings.Replace(cloudCreate, "MergeTree ORDER", "MergeTreeORDER", 1), ""},
		{"concatenated cluster tokens", "app", strings.Replace(sampleCreate, "ON CLUSTER", "ONCLUSTER", 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateCloudCatalog(validationFiles(tc.up, tc.down), tc.database)
			if !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private-payload") || strings.Contains(err.Error(), "private-bad-selector") {
				t.Fatalf("invalid Cloud DDL error=%v", err)
			}
		})
	}
	for _, local := range []string{cloudCreate, cloudDrop} {
		if err := ValidateCatalog(validationFiles(local, ""), "app", "analytics"); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("self-managed profile accepted Cloud DDL: %v", err)
		}
	}
}

func TestCloudCatalogUsesSharedFileAndDirectiveValidation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files fstest.MapFS
	}{
		{"repeatable", fstest.MapFS{"R__refresh.sql": {Data: []byte(cloudCreate)}}},
		{"callback", fstest.MapFS{"afterMigrate.sql": {Data: []byte(cloudCreate)}}},
		{"empty up", validationFiles("-- comment only", "")},
		{"migrate no transaction", validationFiles("-- +migrate Up notransaction\n"+cloudCreate, "")},
		{"goose no transaction", validationFiles("-- +goose NO TRANSACTION\n"+cloudCreate, "")},
		{"down no transaction", validationFiles(cloudCreate, "-- +goose NO TRANSACTION\n"+cloudDrop)},
		{"context", validationFiles("-- +migrate Context prod\n"+cloudCreate, "")},
		{"labels", validationFiles("-- +migrate Label selected\n"+cloudCreate, "")},
		{"duplicate numeric versions", fstest.MapFS{"01_a.sql": {Data: []byte(cloudCreate)}, "1_b.sql": {Data: []byte(cloudCreate)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateCloudCatalog(tc.files, "app"); err == nil {
				t.Fatal("unsupported Cloud catalog accepted")
			}
		})
	}
	combined := fstest.MapFS{"1_accounts.sql": {Data: []byte("-- +migrate Up\n" + cloudCreate + ";\n-- +migrate Down\n" + cloudDrop + ";")}}
	if err := ValidateCloudCatalog(combined, "app"); err != nil {
		t.Fatalf("ordinary Up/Down markers rejected: %v", err)
	}
	files := fstest.MapFS{
		"10_tenth.sql":          {Data: []byte(cloudCreate)},
		"2_second.sql":          {Data: []byte(cloudCreate)},
		"1_first.sql":           {Data: []byte(cloudCreate)},
		"README.md":             {Data: []byte("not SQL")},
		".hidden/3_ignored.sql": {Data: []byte("not valid SQL")},
	}
	loaded, err := loadCloudCatalog(files, "app")
	if err != nil {
		t.Fatal(err)
	}
	versions := make([]string, 0, len(loaded))
	for _, file := range loaded {
		versions = append(versions, file.version)
	}
	if !slices.Equal(versions, []string{"1", "2", "10"}) {
		t.Fatalf("catalog discovery order/count = %v", versions)
	}
}

func TestCloudCompilerPreservesSelfManagedPlanAndChecksum(t *testing.T) {
	f := newJournalFixture(t)
	j := f.journal(t, 0)
	if err := j.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	fsys := validationFiles(strings.Replace(sampleCreate, "analytics", "app_cluster", 1), strings.Replace(sampleDrop, "analytics", "app_cluster", 1))
	runner, err := NewRunner(f.db(t, 0), "app", "app_cluster", testJournalPath, fsys)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := runner.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := source.LoadAll(fsys, chLexical)
	if err != nil {
		t.Fatal(err)
	}
	golden := []migrationFile{{version: "1", checksum: parsed.Files[0].Checksum, description: "accounts", source: parsed.Files[0].Name,
		up:   "CREATE TABLE `app`.`accounts` ON CLUSTER `app_cluster` (id UInt64, name Nullable(String)) ENGINE = MergeTree ORDER BY id",
		down: "DROP TABLE `app`.`accounts` ON CLUSTER `app_cluster` SYNC"}}
	state, err := j.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want, err := planNext(golden, state, migrate.Up, "app", state.targetHash)
	if err != nil || actual.ID != want.ID || actual.SQL != want.SQL || actual.Checksum != want.Checksum {
		t.Fatalf("self-managed compiler changed approval/checksum/SQL: got=%+v want=%+v err=%v", actual, want, err)
	}
}
