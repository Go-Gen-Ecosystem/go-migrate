// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package scylladb

import (
	"errors"
	"testing"
	"testing/fstest"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlrunner"
)

func TestNativeRunnerConstructionIsOfflineAndRejectsUnsafeLifecycle(t *testing.T) {
	for _, files := range []fstest.MapFS{
		{"1_x.up.cql": {Data: []byte("DROP TABLE external_data")}},
		{"1_x.up.cql": {Data: []byte("CREATE TABLE one(id int PRIMARY KEY)")}, "1_x.down.cql": {Data: []byte("DROP TABLE another")}},
		{"1_x.up.cql": {Data: []byte("CREATE TABLE T(id int PRIMARY KEY)")}, "2_x.up.cql": {Data: []byte("CREATE TABLE t(id text PRIMARY KEY)")}},
	} {
		c, err := ParseCatalog(files)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = NewRunner(&gocql.Session{}, "app", c); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("unsafe lifecycle accepted: %v", err)
		}
	}
	files := fstest.MapFS{"1_x.up.cql": {Data: []byte("CREATE TABLE describe(id uuid PRIMARY KEY)")}, "1_x.down.cql": {Data: []byte("DROP TABLE describe")}}
	c, err := ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRunner(&gocql.Session{}, "app", c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Plan(t.Context(), migrate.Direction(42)); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err = NewRunner(nil, "app", c); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err = NewJournal(nil, "app"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if runnerError(cqlrunner.ErrControlState) != ErrControlState || runnerError(migrate.ErrInvalidArgument) != migrate.ErrInvalidArgument {
		t.Fatal("native sentinel identity changed")
	}
	var absent *Runner
	if _, err = absent.Plan(t.Context(), migrate.Up); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if err = absent.Initialize(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if err = absent.Resume(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err = absent.InspectClaim(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err = absent.Status(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
}
