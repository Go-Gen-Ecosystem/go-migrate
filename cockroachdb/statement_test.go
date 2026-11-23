// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
)

func mustCompileStatement(t *testing.T, text string) Statement {
	t.Helper()
	st, err := compileStatement(text)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestStatementCompilesCanonicalSingleColumnPrimaryKey(t *testing.T) {
	var reference Statement
	for i, text := range []string{
		"CREATE TABLE events (id UUID PRIMARY KEY, label STRING NOT NULL)",
		"create table EVENTS (ID uuid not null, LABEL string not null, primary key (ID));",
		"/* nested /* CREATE TABLE bad */ safe */ CrEaTe TABLE events (id UUID NOT NULL PRIMARY KEY, label STRING NOT NULL); -- normal mention of +migrate Up",
	} {
		st := mustCompileStatement(t, text)
		if i == 0 {
			reference = st
		} else if !reflect.DeepEqual(st, reference) {
			t.Fatalf("equivalent schema was not normalized: %+v", st)
		}
		if !st.isCreate || st.PrimaryKey != "id" || st.Table != "events" || !st.Columns[0].NotNull {
			t.Fatalf("incorrect compiled shape: %+v", st)
		}
		want := `CREATE TABLE "App"."events" ("id" UUID NOT NULL, "label" STRING NOT NULL, PRIMARY KEY ("id"))`
		if sql, err := st.SQL("App"); err != nil || sql != want {
			t.Fatalf("qualified canonical SQL=%s %v", sql, err)
		}
		if st.canonicalSQL() != strings.Replace(want, `"App".`, "", 1) {
			t.Fatal("catalog checksum includes target schema")
		}
	}
	quoted := mustCompileStatement(t, `CREATE TABLE "Mixed" ("ID" UUID PRIMARY KEY, "id" INT8, "select" STRING)`)
	if sql, err := quoted.SQL("public"); err != nil || sql != `CREATE TABLE "public"."Mixed" ("ID" UUID NOT NULL, "id" INT8, "select" STRING, PRIMARY KEY ("ID"))` {
		t.Fatalf("quoted identities changed: %s %v", sql, err)
	}
	drop := mustCompileStatement(t, `drop table "Mixed"; /* DROP TABLE ignored; */`)
	if drop.isCreate || len(drop.Columns) != 0 || drop.PrimaryKey != "" {
		t.Fatalf("DROP has creation fields: %+v", drop)
	}
	if sql, err := drop.SQL("App"); err != nil || sql != `DROP TABLE "App"."Mixed"` || drop.canonicalSQL() != `DROP TABLE "Mixed"` {
		t.Fatalf("DROP SQL=%s %v", sql, err)
	}
}

func TestStatementAdmitsOnlyFixedScalarTypes(t *testing.T) {
	for _, name := range []string{"UUID", "BOOL", "INT2", "INT4", "INT8", "FLOAT4", "FLOAT8", "STRING", "BYTES", "DATE", "TIME", "TIMESTAMP", "TIMESTAMPTZ"} {
		t.Run(name, func(t *testing.T) {
			st := mustCompileStatement(t, "CREATE TABLE events (id UUID PRIMARY KEY, item "+strings.ToLower(name)+")")
			if st.Columns[1].Type != name || st.Columns[1].NotNull {
				t.Fatalf("type/nullability changed: %+v", st.Columns[1])
			}
			if _, err := st.SQL("public"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStatementRejectsUnsupportedOrAmbiguousSource(t *testing.T) {
	for _, text := range []string{
		"", "SELECT 1", "CREATE TEMP TABLE events (id UUID PRIMARY KEY)", "CREATE TABLE IF NOT EXISTS events (id UUID PRIMARY KEY)",
		"CREATE TABLE public.events (id UUID PRIMARY KEY)", "CREATE TABLE db.public.events (id UUID PRIMARY KEY)",
		"CREATE TABLE events ()", "CREATE TABLE events (id UUID)", "CREATE TABLE events (PRIMARY KEY (id))",
		"CREATE TABLE events (id UUID, PRIMARY KEY (missing))", "CREATE TABLE events (id UUID, item INT8, PRIMARY KEY (id,item))",
		"CREATE TABLE events (id UUID PRIMARY KEY, ID INT8)", `CREATE TABLE events ("id" UUID PRIMARY KEY, id INT8)`,
		"CREATE TABLE events (id UUID PRIMARY KEY, other UUID PRIMARY KEY)", "CREATE TABLE events (id UUID PRIMARY KEY, PRIMARY KEY (id))",
		"CREATE TABLE events (id UUID NOT NULL NOT NULL PRIMARY KEY)", "CREATE TABLE events (id UUID PRIMARY KEY PRIMARY KEY)",
		"CREATE TABLE events (id UUID NULL PRIMARY KEY)", "CREATE TABLE events (id UUID PRIMARY KEY,)",
		"CREATE TABLE events (id UUID DEFAULT gen_random_uuid() PRIMARY KEY)", "CREATE TABLE events (id INT8 GENERATED ALWAYS AS IDENTITY PRIMARY KEY)",
		"CREATE TABLE events (id UUID PRIMARY KEY, item STRING UNIQUE)", "CREATE TABLE events (id UUID PRIMARY KEY, CHECK (id IS NOT NULL))",
		"CREATE TABLE events (id UUID PRIMARY KEY) WITH (ttl_expire_after='1 day')", "CREATE TABLE events (id UUID PRIMARY KEY) LOCALITY REGIONAL BY TABLE",
		"CREATE TABLE events (id UUID PRIMARY KEY); DROP TABLE foreign_table", "CREATE TABLE events (id UUID PRIMARY KEY);;",
		"DROP TABLE IF EXISTS events", "DROP TABLE public.events", "DROP TABLE events CASCADE", "DROP TABLE events RESTRICT", "DROP TABLE events; SELECT 1",
		"CREATE TABLE select (id UUID PRIMARY KEY)", "CREATE TABLE events (user UUID PRIMARY KEY)", "DROP TABLE current_user",
		"CREATE TABLE gomigrate_control (id UUID PRIMARY KEY)", `DROP TABLE "GoMigrate_history"`, "CREATE TABLE events (gomigrate_id UUID PRIMARY KEY)",
		`CREATE TABLE "unsafe.name" (id UUID PRIMARY KEY)`, `CREATE TABLE "unsafe""name" (id UUID PRIMARY KEY)`, "CREATE TABLE 1events (id UUID PRIMARY KEY)",
		"CREATE TABLE événements (id UUID PRIMARY KEY)", "CREATE TABLE events (id UUID PRIMARY KEY, value ſTRING)",
		`DROP TABLE "unfinished`, "DROP TABLE events /* unfinished", "DROP TABLE events /* outer /* inner */", "DROP TABLE events */",
		"DROP TABLE events -- text\x00", "CREATE TABLE events (id UUID PRIMARY KEY, item STRING DEFAULT 'private-value')",
	} {
		if _, err := compileStatement(text); !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private-value") {
			t.Fatalf("unsupported source accepted or leaked: %q: %v", text, err)
		}
	}
	for _, name := range []string{"INT", "INTEGER", "SMALLINT", "BIGINT", "FLOAT", "DOUBLE PRECISION", "DECIMAL", "NUMERIC", "STRING(20)", "INT8[]", "JSONB", "public.uuid", `"INT8"`} {
		if _, err := compileStatement("CREATE TABLE events (id UUID PRIMARY KEY, item " + name + ")"); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("non-profile type %s accepted: %v", name, err)
		}
	}
}

func TestStatementRejectsExecutableDirectivesButPreservesComments(t *testing.T) {
	for _, directive := range []string{"-- +migrate Up", "--+MIGRATE NoTransaction", "-- \t+gOoSe NO TRANSACTION", "-- +goose"} {
		for _, text := range []string{directive + "\nDROP TABLE events", "DROP TABLE events; " + directive} {
			if _, err := compileStatement(text); !errors.Is(err, migrate.ErrInvalidArgument) {
				t.Fatalf("directive was silently ignored: %v", err)
			}
		}
	}
	st := mustCompileStatement(t, "/* Unicode comentário; -- +migrate Up /* nested */ */ DROP -- ordinary +goose mention\n TABLE events; -- prose about +migrate")
	if st.canonicalSQL() != `DROP TABLE "events"` {
		t.Fatal("comments changed the canonical statement")
	}
}

func TestStatementBoundsAndTypedMutationGuards(t *testing.T) {
	longName := strings.Repeat("a", 63)
	if st := mustCompileStatement(t, "CREATE TABLE "+longName+" ("+longName+" UUID PRIMARY KEY)"); st.Table != longName {
		t.Fatal("63-byte identifier changed")
	}
	for _, text := range []string{"DROP TABLE " + longName + "a", "CREATE TABLE events (" + longName + "a UUID PRIMARY KEY)", strings.Repeat(" ", nativecatalog.MaxFileBytes+1)} {
		if _, err := compileStatement(text); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal("identifier/source limit not enforced")
		}
	}
	columns := []string{"id UUID PRIMARY KEY"}
	for i := 1; i < statementMaxColumns; i++ {
		columns = append(columns, fmt.Sprintf("c%d INT8", i))
	}
	st := mustCompileStatement(t, "CREATE TABLE events ("+strings.Join(columns, ", ")+")")
	if len(st.Columns) != statementMaxColumns {
		t.Fatal("column bound changed")
	}
	if _, err := compileStatement("CREATE TABLE events (" + strings.Join(columns, ", ") + ", extra INT8)"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal("column limit not enforced")
	}
	for _, schema := range []string{"", "a.b", `public"; DROP SCHEMA public`, "unicodeé", strings.Repeat("a", 64)} {
		if _, err := st.SQL(schema); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal("unsafe schema binding admitted")
		}
	}
	for _, change := range []func(*Statement){
		func(s *Statement) { s.Table = "gomigrate_control" },
		func(s *Statement) { s.Table = `events";DROP TABLE other` },
		func(s *Statement) { s.Columns[0].Type = "INT" },
		func(s *Statement) { s.Columns[0].NotNull = false },
		func(s *Statement) { s.PrimaryKey = "missing" },
		func(s *Statement) { s.Columns = append(s.Columns, s.Columns[0]) },
		func(s *Statement) { s.isCreate = false },
	} {
		st := mustCompileStatement(t, "CREATE TABLE events (id UUID PRIMARY KEY)")
		change(&st)
		if _, err := st.SQL("public"); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal("mutated statement bypassed structural validation")
		}
	}
}
