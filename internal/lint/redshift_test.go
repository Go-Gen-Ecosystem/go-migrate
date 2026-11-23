// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package lint

import (
	"slices"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/internal/script"
)

var redshiftLexical = script.Lexical{DollarQuotes: true}

func TestRedshiftTransactionAndDataMoveRules(t *testing.T) {
	for _, tc := range []struct {
		name, sql string
		noTx      bool
		want      []string
	}{
		{"truncate", "TRUNCATE staging", false, []string{"truncate", "redshift-truncate-commit"}},
		{"truncate table", "truncate TABLE app.staging;", false, []string{"truncate", "redshift-truncate-commit"}},
		{"truncate nontransactional remains destructive", "TRUNCATE staging", true, []string{"truncate"}},
		{"truncate quoted target", `TRUNCATE "TABLE"`, false, []string{"truncate", "redshift-truncate-commit"}},
		{"truncate temporary target", "TRUNCATE #staging", false, []string{"truncate", "redshift-truncate-commit"}},
		{"append", "ALTER TABLE target APPEND FROM source", false, []string{"redshift-append-in-transaction", "redshift-append-data-move"}},
		{"append ignoreextra", "ALTER TABLE target APPEND FROM source IGNOREEXTRA", true, []string{"redshift-append-data-move"}},
		{"append filltarget", "ALTER TABLE target APPEND FROM source FILLTARGET", false, []string{"redshift-append-in-transaction", "redshift-append-data-move"}},
		{"append quotes comments and qualifications", "alter/* APPEND FROM decoy */table app . \"target.with.dot\" APPEND\nFROM \"schema name\" . \"source\"\"quoted\";", false, []string{"redshift-append-in-transaction", "redshift-append-data-move"}},
		{"append quoted keyword target", `ALTER TABLE "APPEND FROM" APPEND FROM "TRUNCATE"`, true, []string{"redshift-append-data-move"}},
		{"vacuum", "VACUUM", false, []string{"redshift-vacuum-in-transaction"}},
		{"vacuum delete only", "VACUUM DELETE ONLY app.events TO 80 PERCENT", false, []string{"redshift-vacuum-in-transaction"}},
		{"vacuum nontransactional", "VACUUM FULL events", true, nil},
		{"generic destructive rules", "DROP TABLE old_data", false, []string{"drop-table"}},
		{"generic drop column", "ALTER TABLE events DROP COLUMN obsolete", false, []string{"drop-column"}},
		{"generic rename", "ALTER TABLE events RENAME COLUMN old TO newer", false, []string{"rename"}},
		{"generic unbounded update", "UPDATE events SET active = true", false, []string{"unbounded-write"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues := Check(Migration{Dialect: "redshift", Lexical: redshiftLexical, Up: []string{tc.sql}, NoTx: tc.noTx})
			if got := rulesOf(issues); !slices.Equal(got, tc.want) {
				t.Fatalf("rules=%v want=%v", got, tc.want)
			}
			for _, issue := range issues {
				if strings.HasSuffix(issue.Rule, "-in-transaction") || issue.Rule == "redshift-truncate-commit" {
					if issue.Severity != Error || issue.Statement != 1 || issue.Hint == "" {
						t.Fatalf("missing actionable transaction error: %+v", issue)
					}
				}
			}
		})
	}
}

func TestRedshiftRulesKeepNamesCommentsAndBodiesOpaque(t *testing.T) {
	for _, sql := range []string{
		`"TRUNCATE" staging`, `TRUNCATE$archive staging`, `TRUNCATED staging`,
		`"VACUUM" events`, `VACUUMING events`,
		`ALTER TABLE events ADD COLUMN "APPEND FROM" varchar(80)`,
		`ALTER TABLE events APPEND$archive FROM staging`,
		`ALTER TABLE events "APPEND" FROM staging`,
		`ALTER TABLE events APPEND "FROM" staging`,
		`ALTER TABLE events APPEND FROM`,
		`ALTER TABLE events APPEND FROM staging IGNOREEXTRA FILLTARGET`,
		`ALTER TABLE 'events' APPEND FROM staging`,
		`ALTER TABLE events APPEND FROM 'staging'`,
		`ALTER TABLE E'events' APPEND FROM staging`,
		`ALTER TABLE events APPEND FROM U&'staging'`,
		`TRUNCATE E'events'`,
		`SELECT 'TRUNCATE events; ALTER TABLE target APPEND FROM source; VACUUM'`,
		`SELECT $$TRUNCATE events; ALTER TABLE target APPEND FROM source; VACUUM$$`,
		"SELECT 1 /* TRUNCATE events; VACUUM */ -- ALTER TABLE target APPEND FROM source",
		"-- TRUNCATE events;\n/* VACUUM; ALTER TABLE t APPEND FROM s; */ SELECT 1",
		`CREATE OR REPLACE PROCEDURE p() AS $$ BEGIN TRUNCATE events; END; $$ LANGUAGE plpgsql`,
	} {
		if got := Check(Migration{Dialect: "redshift", Lexical: redshiftLexical, Up: []string{sql}}); len(got) != 0 {
			t.Fatalf("matched opaque or non-command tokens: %q rules=%v", sql, rulesOf(got))
		}
	}
}

func TestRedshiftStatementBlockAndSuppressionUseRealParser(t *testing.T) {
	content := []byte(`-- +migrate Lint ignore=redshift-truncate-commit
-- +migrate Up
-- +migrate StatementBegin
SELECT 1; TRUNCATE staging;
ALTER TABLE target APPEND FROM source;
-- +migrate StatementEnd
-- +migrate Down
VACUUM;
`)
	parsed, err := script.Parse(content, script.Up, redshiftLexical)
	if err != nil {
		t.Fatal(err)
	}
	up, down := parsed.Up.Statements(redshiftLexical), parsed.Down.Statements(redshiftLexical)
	if len(up) != 1 {
		t.Fatalf("fixture did not preserve statement block: %v", up)
	}
	issues := Check(Migration{Dialect: "redshift", Lexical: redshiftLexical, Up: up, Down: down, NoTx: parsed.NoTx, Ignore: parsed.Meta.LintIgnore})
	want := []string{"truncate", "redshift-append-in-transaction", "redshift-append-data-move"}
	if !slices.Equal(rulesOf(issues), want) {
		t.Fatalf("block rules=%v want=%v", rulesOf(issues), want)
	}
	if issues[0].SQL != "TRUNCATE staging" || issues[0].Statement != 1 {
		t.Fatalf("finding lost block source position: %+v", issues[0])
	}
	ids := RuleIDs()
	for _, id := range []string{"redshift-truncate-commit", "redshift-append-in-transaction", "redshift-append-data-move", "redshift-vacuum-in-transaction"} {
		if !slices.Contains(ids, id) {
			t.Fatalf("rule missing from suppression registry: %s", id)
		}
	}
	parsed, err = script.Parse([]byte("-- +migrate Up notransaction\nTRUNCATE staging;\nALTER TABLE target APPEND FROM source;\nVACUUM;"), script.Up, redshiftLexical)
	if err != nil {
		t.Fatal(err)
	}
	issues = Check(Migration{Dialect: "redshift", Lexical: redshiftLexical, Up: parsed.Up.Statements(redshiftLexical), NoTx: parsed.NoTx})
	if !slices.Equal(rulesOf(issues), []string{"truncate", "redshift-append-data-move"}) {
		t.Fatalf("nontransactional declaration=%v", rulesOf(issues))
	}
}

func TestRedshiftRulesDoNotChangeOtherDialects(t *testing.T) {
	for _, dialect := range []string{"postgres", "mysql", "sqlite"} {
		issues := Check(Migration{Dialect: dialect, Lexical: lexicals[dialect], Up: []string{"TRUNCATE events", "ALTER TABLE target APPEND FROM source", "VACUUM"}})
		for _, issue := range issues {
			if strings.HasPrefix(issue.Rule, "redshift-") {
				t.Fatalf("Redshift rule applied to %s: %s", dialect, issue.Rule)
			}
		}
	}
}
