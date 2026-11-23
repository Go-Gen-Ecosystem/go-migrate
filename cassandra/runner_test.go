// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"errors"
	"reflect"
	"testing"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlrunner"
)

func TestPublicRunnerTypesSentinelsAndInvalidInputsRemainNative(t *testing.T) {
	for _, value := range []any{Statement{}, Column{}, Migration{}, Catalog{}, Plan{}, ClaimStatus{}} {
		if reflect.TypeOf(value).PkgPath() != "github.com/go-gen-ecosystem/go-migrate/cassandra" {
			t.Fatalf("public Cassandra type identity changed: %T", value)
		}
	}
	if runnerError(cqlrunner.ErrControlState) != ErrControlState || runnerError(migrate.ErrInvalidArgument) != migrate.ErrInvalidArgument {
		t.Fatal("public sentinel identity changed")
	}
	var r *Runner
	if _, err := r.Plan(t.Context(), migrate.Up); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := r.Execute(t.Context(), migrate.Up, ""); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if err := r.Initialize(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if err := r.Resume(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := r.InspectClaim(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := r.Status(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := NewJournal(nil, "app"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	c, err := ParseCatalog(catalogFixture("CREATE TABLE events(id uuid PRIMARY KEY)"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = NewRunner(nil, "app", c); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	r, err = NewRunner(&gocql.Session{}, "app", c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Plan(t.Context(), migrate.Direction(42)); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
}
