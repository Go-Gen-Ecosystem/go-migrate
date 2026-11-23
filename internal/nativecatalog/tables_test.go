// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package nativecatalog_test

import (
	"errors"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
)

func TestLoadTablesRendersOnlyAdmittedUp(t *testing.T) {
	type statement struct {
		name   string
		create bool
	}
	for _, tc := range []struct {
		name, up, down string
		valid          bool
	}{
		{"paired", "CREATE TABLE a", "DROP TABLE a", true},
		{"irreversible", "CREATE TABLE a", "", true},
		{"drop up", "DROP TABLE a", "", false},
		{"create down", "CREATE TABLE a", "CREATE TABLE a", false},
		{"mismatched down", "CREATE TABLE a", "DROP TABLE b", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := fstest.MapFS{"1_a.up.sql": {Data: []byte(tc.up)}}
			if tc.down != "" {
				files["1_a.down.sql"] = &fstest.MapFile{Data: []byte(tc.down)}
			}
			renders := 0
			entries, err := nativecatalog.LoadTables(files, func(data []byte) (statement, error) {
				switch string(data) {
				case "CREATE TABLE a":
					return statement{name: "a", create: true}, nil
				case "DROP TABLE a":
					return statement{name: "a"}, nil
				case "DROP TABLE b":
					return statement{name: "b"}, nil
				default:
					return statement{}, migrate.ErrInvalidArgument
				}
			}, func(s statement) (string, bool) {
				return s.name, s.create
			}, func(s statement) string {
				renders++
				if !s.create {
					t.Fatal("rendered an unused DROP")
				}
				return "CREATE TABLE a"
			}, func(metadata migrate.Migration, _, _ statement) migrate.Migration {
				return metadata
			})
			if tc.valid {
				if err != nil || len(entries) != 1 || renders != 1 {
					t.Fatalf("valid catalog: entries=%d renders=%d error=%v", len(entries), renders, err)
				}
			} else if !errors.Is(err, migrate.ErrInvalidArgument) || entries != nil || renders != 0 {
				t.Fatalf("invalid pair rendered or returned entries: renders=%d error=%v", renders, err)
			}
		})
	}
}
