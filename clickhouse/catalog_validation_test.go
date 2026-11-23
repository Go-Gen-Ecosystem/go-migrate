// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func validationFiles(up, down string) fstest.MapFS {
	fsys := fstest.MapFS{"01_accounts.up.sql": {Data: []byte(up)}}
	if down != "" {
		fsys["01_accounts.down.sql"] = &fstest.MapFile{Data: []byte(down)}
	}
	return fsys
}

func TestValidateClickHouseCatalogOptionalTargetScope(t *testing.T) {
	for _, tc := range []struct {
		name, database, cluster, up, down string
		invalid                           bool
	}{
		{name: "undeclared database", up: sampleCreate, down: sampleDrop},
		{name: "selected cluster only", cluster: "analytics", up: sampleCreate, down: sampleDrop},
		{name: "selected database only", database: "testdb", up: sampleCreate, down: sampleDrop},
		{name: "qualified scope inferred", up: strings.Replace(sampleCreate, "TABLE accounts", "TABLE testdb.accounts", 1), down: sampleDrop},
		{name: "configured target", database: "testdb", cluster: "analytics", up: sampleCreate, down: sampleDrop},
		{name: "wrong selected database", database: "otherdb", up: strings.Replace(sampleCreate, "TABLE accounts", "TABLE testdb.accounts", 1), invalid: true},
		{name: "wrong selected cluster", cluster: "othercluster", up: sampleCreate, invalid: true},
		{name: "mixed declared databases", up: strings.Replace(sampleCreate, "TABLE accounts", "TABLE testdb.accounts", 1), down: strings.Replace(sampleDrop, "TABLE accounts", "TABLE otherdb.accounts", 1), invalid: true},
		{name: "mixed declared clusters", up: sampleCreate, down: strings.Replace(sampleDrop, "analytics", "othercluster", 1), invalid: true},
		{name: "invalid database selector", database: "private-bad-selector", up: sampleCreate, invalid: true},
		{name: "system selector", database: "system", up: sampleCreate, invalid: true},
		{name: "system declaration", up: strings.Replace(sampleCreate, "TABLE accounts", "TABLE system.accounts", 1), invalid: true},
		{name: "information schema declaration", up: strings.Replace(sampleCreate, "TABLE accounts", "TABLE information_schema.accounts", 1), invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateCatalog(validationFiles(tc.up, tc.down), tc.database, tc.cluster)
			if tc.invalid {
				if !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private-bad-selector") {
					t.Fatalf("invalid scope error=%v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
	if err := ValidateCatalog(nil, "", ""); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("nil catalog error=%v", err)
	}
	if err := ValidateCatalog(fstest.MapFS{}, "", ""); err != nil {
		t.Fatalf("empty offline catalog=%v", err)
	}
}

func TestValidateClickHouseCatalogUsesProductionGrammar(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   fstest.MapFS
		invalid bool
	}{
		{name: "valid", files: validationFiles(sampleCreate, sampleDrop)},
		{name: "SQL SETTINGS override", files: validationFiles(sampleCreate+" SETTINGS log_comment = 'private-payload'", ""), invalid: true},
		{name: "multiple commands", files: validationFiles(sampleCreate+";"+sampleDrop, ""), invalid: true},
		{name: "unsupported database command", files: validationFiles("DROP DATABASE private_payload ON CLUSTER analytics", ""), invalid: true},
		{name: "unsupported engine", files: validationFiles(strings.Replace(sampleCreate, "MergeTree", "Memory", 1), ""), invalid: true},
		{name: "callback", files: fstest.MapFS{"afterMigrate.sql": {Data: []byte(sampleCreate)}}, invalid: true},
		{name: "repeatable", files: fstest.MapFS{"R__accounts.sql": {Data: []byte(sampleCreate)}}, invalid: true},
		{name: "split migrate transaction directive", files: validationFiles("-- +migrate Up notransaction\n"+sampleCreate, ""), invalid: true},
		{name: "combined migrate transaction directive", files: fstest.MapFS{"01_accounts.sql": {Data: []byte("-- +migrate Up notransaction\n" + sampleCreate + ";\n-- +migrate Down\n" + sampleDrop)}}, invalid: true},
		{name: "combined goose transaction directive", files: fstest.MapFS{"01_accounts.sql": {Data: []byte("-- +goose NO TRANSACTION\n-- +goose Up\n" + sampleCreate + ";\n-- +goose Down\n" + sampleDrop)}}, invalid: true},
		{name: "split goose transaction directive", files: validationFiles("-- +goose NO TRANSACTION\n"+sampleCreate, ""), invalid: true},
		{name: "split down transaction directive", files: validationFiles(sampleCreate, "-- +goose NO TRANSACTION\n"+sampleDrop), invalid: true},
		{name: "hidden ancillary", files: fstest.MapFS{".hidden/1_bad.sql": {Data: []byte("invalid")}, "README.md": {Data: []byte("documentation")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offlineErr := ValidateCatalog(tc.files, "testdb", "analytics")
			// Exercise NewRunner itself with the same catalog. Its constructor
			// must validate the same grammar without any metadata reads.
			_, onlineErr := NewRunner(evidenceDB(t), "testdb", "analytics", "/gomigrate/analytics/testdb/history", tc.files)
			if (offlineErr != nil) != tc.invalid || (onlineErr != nil) != tc.invalid {
				t.Fatalf("validation diverged: offline=%v runner=%v", offlineErr, onlineErr)
			}
			if offlineErr != nil && strings.Contains(offlineErr.Error(), "private-payload") {
				t.Fatal("structural validation leaked SQL values")
			}
		})
	}
	fsys := validationFiles(sampleCreate, "")
	if err := ValidateCatalog(fsys, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRunner(evidenceDB(t), "", "analytics", "/gomigrate/analytics//history", fsys); err == nil {
		t.Fatal("offline inference granted an execution database")
	}
}
