// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
)

func TestStatementCanonicalFirebirdNamesAndPrimaryKey(t *testing.T) {
	var first Statement
	for i, sql := range []string{
		"CREATE TABLE events (id INTEGER PRIMARY KEY, active BOOLEAN NOT NULL)",
		"create table EVENTS (ID integer not null, ACTIVE boolean not null, primary key (id));",
		"/* Unicode comment: informação */ CREATE TABLE Events (Id INTEGER NOT NULL PRIMARY KEY, Active BOOLEAN NOT NULL); -- ordinary +goose mention",
	} {
		st, err := compileStatement(sql)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = st
		} else if !reflect.DeepEqual(first, st) {
			t.Fatalf("equivalent definitions differ: %#v %#v", first, st)
		}
		want := `CREATE TABLE "EVENTS" ("ID" INTEGER NOT NULL, "ACTIVE" BOOLEAN NOT NULL, PRIMARY KEY ("ID"))`
		if got, err := st.SQL(); err != nil || got != want || st.canonicalSQL() != want {
			t.Fatalf("canonical SQL = %q, %v", got, err)
		}
	}
	quoted, err := compileStatement(`CREATE TABLE "Mixed" ("id" BIGINT PRIMARY KEY, "ID" SMALLINT, "SELECT" DATE)`)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := quoted.SQL(); err != nil || got != `CREATE TABLE "Mixed" ("id" BIGINT NOT NULL, "ID" SMALLINT, "SELECT" DATE, PRIMARY KEY ("id"))` {
		t.Fatalf("quoted identities changed: %q %v", got, err)
	}
	drop, err := compileStatement(`drop table "Mixed"; /* ignored */`)
	if err != nil || drop.isCreate || len(drop.Columns) != 0 || drop.PrimaryKey != "" {
		t.Fatalf("DROP shape = %#v, %v", drop, err)
	}
	if got, err := drop.SQL(); err != nil || got != `DROP TABLE "Mixed"` {
		t.Fatalf("DROP SQL = %q %v", got, err)
	}
	if _, err := compileStatement(`CREATE TABLE app$events (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("valid regular dollar identifier rejected: %v", err)
	}
	if _, err := compileStatement(`CREATE TABLE "_Events" (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("valid quoted underscore identifier rejected: %v", err)
	}
}

func TestStatementFirebirdFixedScalarTypes(t *testing.T) {
	for _, typ := range []string{"SMALLINT", "INTEGER", "BIGINT", "BOOLEAN", "DATE", "TIME", "TIMESTAMP"} {
		st, err := compileStatement("CREATE TABLE events (id INTEGER PRIMARY KEY, item " + strings.ToLower(typ) + ")")
		if err != nil || st.Columns[1].Type != typ || st.Columns[1].NotNull {
			t.Fatalf("type %s: %#v %v", typ, st, err)
		}
	}
}

func TestStatementFirebirdRejectsUnsupportedSyntax(t *testing.T) {
	for _, sql := range []string{
		"", "CREATE TABLE events (id INTEGER)", "CREATE TABLE events ()", "DROP TABLE events CASCADE",
		"CREATE TABLE IF NOT EXISTS events (id INTEGER PRIMARY KEY)", "DROP TABLE IF EXISTS events",
		"CREATE TABLE app.events (id INTEGER PRIMARY KEY)", "DROP TABLE app.events",
		"RECREATE TABLE events (id INTEGER PRIMARY KEY)", "ALTER TABLE events ADD item INTEGER",
		"CREATE TABLE events (id INTEGER PRIMARY KEY, ID BIGINT)", `CREATE TABLE events (id INTEGER PRIMARY KEY, "ID" BIGINT)`,
		"CREATE TABLE events (id INTEGER PRIMARY KEY, item INTEGER PRIMARY KEY)",
		"CREATE TABLE events (id INTEGER, item INTEGER, PRIMARY KEY(id,item))",
		"CREATE TABLE events (id INTEGER, PRIMARY KEY(missing))", "CREATE TABLE events (id INTEGER PRIMARY KEY NOT NULL NOT NULL)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY DEFAULT 1)", "CREATE TABLE events (id INTEGER GENERATED ALWAYS AS IDENTITY PRIMARY KEY)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY) SQL SECURITY DEFINER", "CREATE TABLE events (id INTEGER PRIMARY KEY); DROP TABLE events",
		"CREATE TABLE events (id INTEGER PRIMARY KEY);;", "DROP TABLE events; SELECT 1 FROM RDB$DATABASE",
		"CREATE TABLE events (id INT PRIMARY KEY)", "CREATE TABLE events (id NUMBER PRIMARY KEY)",
		"CREATE TABLE events (id FLOAT PRIMARY KEY)", "CREATE TABLE events (id DOUBLE PRECISION PRIMARY KEY)",
		"CREATE TABLE events (id DECIMAL(10,2) PRIMARY KEY)", "CREATE TABLE events (id UUID PRIMARY KEY)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY, item VARCHAR(30))", "CREATE TABLE events (id TIME WITH TIME ZONE PRIMARY KEY)",
		"CREATE TABLE select (id INTEGER PRIMARY KEY)", "CREATE TABLE events (select INTEGER PRIMARY KEY)",
		"CREATE TABLE _events (id INTEGER PRIMARY KEY)", "CREATE TABLE évenements (id INTEGER PRIMARY KEY)",
		`CREATE TABLE "bad name" (id INTEGER PRIMARY KEY)`, `CREATE TABLE "bad""name" (id INTEGER PRIMARY KEY)`,
		"CREATE TABLE events (id INTEGER PRIMARY KEY) /* unclosed", `DROP TABLE "events`,
		"/* outer /* nested */ stray */ CREATE TABLE events (id INTEGER PRIMARY KEY)",
		"-- +migrate Context production\nDROP TABLE events", "DROP TABLE events -- +GoOsE NO TRANSACTION",
		"DROP TABLE events\x00", "DROP TABLE events\xff", "SET TERM ^ ;", "EXECUTE BLOCK AS BEGIN END",
	} {
		t.Run(sql, func(t *testing.T) {
			_, err := compileStatement(sql)
			if !errors.Is(err, migrate.ErrInvalidArgument) || err != errStatementSyntax {
				t.Fatalf("unsafe syntax accepted or error leaked input: %v", err)
			}
		})
	}
	// The engine stops at the first */; text inside that first comment is inert.
	if _, err := compileStatement("/* outer /* ordinary comment */ DROP TABLE events"); err != nil {
		t.Fatalf("nonnested comment semantics changed: %v", err)
	}
	for _, name := range []string{"GOMIGRATE_CONTROL", "gomigrate_private", "RDB$RELATIONS", "rdb$private", "MON$DATABASE", "SEC$USERS", "SQL$INTERNAL"} {
		if _, err := compileStatement(`DROP TABLE "` + name + `"`); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("protected object accepted: %s", name)
		}
		if _, err := compileStatement(`CREATE TABLE events ("` + name + `" INTEGER PRIMARY KEY)`); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("protected column accepted: %s", name)
		}
	}
}

func TestStatementFirebirdBoundsAndMutation(t *testing.T) {
	name := strings.Repeat("a", 63)
	st, err := compileStatement("CREATE TABLE " + name + " (id INTEGER PRIMARY KEY)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := compileStatement("DROP TABLE " + name + "a"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal("identifier bound not enforced")
	}
	var b strings.Builder
	b.WriteString("CREATE TABLE events (id INTEGER PRIMARY KEY")
	for i := 1; i < statementMaxColumns; i++ {
		_, _ = fmt.Fprintf(&b, ", c%d INTEGER", i)
	}
	b.WriteByte(')')
	if max, err := compileStatement(b.String()); err != nil || len(max.Columns) != statementMaxColumns {
		t.Fatalf("maximum column count: %v", err)
	}
	if _, err := compileStatement(strings.TrimSuffix(b.String(), ")") + ", overflow INTEGER)"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal("column quota not enforced")
	}
	if _, err := compileStatement(strings.Repeat(" ", nativecatalog.MaxFileBytes) + "DROP TABLE events"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal("input quota not enforced")
	}
	for _, mutate := range []func(*Statement){
		func(s *Statement) { s.Table = "bad; DROP TABLE other" },
		func(s *Statement) { s.Columns[0].Type = "INT" },
		func(s *Statement) { s.Columns[0].NotNull = false },
		func(s *Statement) { s.PrimaryKey = "missing" },
		func(s *Statement) { s.Columns = append(s.Columns, s.Columns[0]) },
	} {
		copy := st
		copy.Columns = append([]Column(nil), st.Columns...)
		mutate(&copy)
		if sql, err := copy.SQL(); !errors.Is(err, migrate.ErrInvalidArgument) || sql != "" {
			t.Fatalf("mutated SQL accepted: %q %v", sql, err)
		}
	}
}
