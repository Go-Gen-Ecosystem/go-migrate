// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package lint_test

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func firebirdLint(t *testing.T, up string) []migrate.Finding {
	t.Helper()
	findings, err := migrate.Lint("firebird", migrate.WithFS(fstest.MapFS{
		"1_change.sql": {Data: []byte("-- +migrate Up\n" + up + "\n-- +migrate Down\nSELECT 1 FROM RDB$DATABASE;\n")},
	}))
	if err != nil {
		t.Fatal(err)
	}
	return findings
}

func findingRules(findings []migrate.Finding) []string {
	rules := make([]string, 0, len(findings))
	for _, f := range findings {
		rules = append(rules, f.Rule)
	}
	return rules
}

func TestFirebirdRecreateAndGenericRulesFromMigrationFiles(t *testing.T) {
	for _, tc := range []struct {
		name, sql string
		want      []string
	}{
		{"recreate", "RECREATE TABLE legacy (id INTEGER);", []string{"firebird-recreate-table"}},
		{"quoted target and comments", `recreate /* comment */ table "legacy table" (id INTEGER);`, []string{"firebird-recreate-table"}},
		{"temporary", "RECREATE GLOBAL TEMPORARY TABLE legacy (id INTEGER) ON COMMIT DELETE ROWS;", []string{"firebird-recreate-table"}},
		{"external", "RECREATE TABLE legacy EXTERNAL FILE '/private/not-opened.dat' (id INTEGER);", []string{"firebird-recreate-table"}},
		{"external Q literal", "RECREATE TABLE legacy EXTERNAL q'[/private/not-opened's.dat]' (id INTEGER);", []string{"firebird-recreate-table"}},
		{"nonnested comment", "/* comment contains /* marker */ RECREATE TABLE legacy (id INTEGER);", []string{"firebird-recreate-table"}},
		{"create is additive", "CREATE TABLE legacy (id INTEGER);", nil},
		{"delete without predicate", "DELETE FROM legacy;", []string{"unbounded-write"}},
		{"quoted WHERE is not predicate", `DELETE FROM "rows WHERE key";`, []string{"unbounded-write"}},
		{"update without predicate", "UPDATE legacy SET id = 1;", []string{"unbounded-write"}},
		{"subquery WHERE is not outer predicate", "UPDATE legacy SET id = (SELECT id FROM source WHERE active = 1);", []string{"unbounded-write"}},
		{"bounded delete", "DELETE FROM legacy WHERE id = 1;", nil},
		{"batch delete", "DELETE FROM legacy ROWS 1;", nil},
		{"batch update", "UPDATE legacy SET id = 1 ROWS 1;", nil},
		{"upsert", "UPDATE OR INSERT INTO legacy (id) VALUES (1) MATCHING (id);", nil},
		{"drop table", "DROP TABLE legacy;", []string{"drop-table"}},
		{"quoted action comma", `ALTER TABLE "legacy table" DROP "column, RENAME decoy";`, []string{"drop-column"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			findings := firebirdLint(t, tc.sql)
			if got := findingRules(findings); !slices.Equal(got, tc.want) {
				t.Fatalf("rules=%v want=%v", got, tc.want)
			}
			for _, f := range findings {
				if f.Version != "1" || f.Source != "1_change.sql" || f.Statement != 1 || f.Severity != "warning" || f.Message == "" || f.Hint == "" {
					t.Fatalf("finding lost source or actionable severity: %+v", f)
				}
			}
		})
	}
}

func TestFirebirdAutonomousBlocksAreRecognizedAsPSQL(t *testing.T) {
	for _, code := range []string{
		"EXECUTE BLOCK AS BEGIN IN AUTONOMOUS TRANSACTION DO INSERT INTO audit_log VALUES (1); END",
		"CREATE OR ALTER PROCEDURE p AS BEGIN IN /* note */ AUTONOMOUS TRANSACTION DO BEGIN INSERT INTO audit_log VALUES (1); END END",
		"RECREATE TRIGGER tr ACTIVE BEFORE INSERT ON legacy AS BEGIN IN AUTONOMOUS TRANSACTION DO INSERT INTO audit_log VALUES (1); END",
		"EXECUTE BLOCK AS BEGIN EXECUTE STATEMENT q'[INSERT INTO audit_log VALUES ('message')]' WITH AUTONOMOUS TRANSACTION; END",
		"EXECUTE BLOCK AS BEGIN\n-- +migrate Lint ignore=firebird-autonomous-transaction\nIN AUTONOMOUS TRANSACTION DO INSERT INTO audit_log VALUES (1); END",
	} {
		up := "-- +migrate StatementBegin\n" + code + "\n-- +migrate StatementEnd\n"
		findings := firebirdLint(t, up)
		if !slices.Equal(findingRules(findings), []string{"firebird-autonomous-transaction"}) {
			t.Fatalf("PSQL warning omitted or body split: %v", findingRules(findings))
		}
	}
}

func TestFirebirdQuotedTextAndProcedureBodiesDoNotInventOperations(t *testing.T) {
	for _, up := range []string{
		"SELECT 'RECREATE TABLE t (id INT); IN AUTONOMOUS TRANSACTION DO' FROM RDB$DATABASE;",
		"SELECT q'[RECREATE TABLE t (id INT); it is 'literal' IN AUTONOMOUS TRANSACTION DO]' FROM RDB$DATABASE;",
		"-- RECREATE TABLE t (id INT);\n/* IN AUTONOMOUS TRANSACTION DO */ SELECT 1 FROM RDB$DATABASE;",
		`SELECT "RECREATE TABLE", "IN AUTONOMOUS TRANSACTION DO" FROM legacy;`,
		"-- +migrate StatementBegin\nCREATE PROCEDURE p AS BEGIN DELETE FROM legacy; END\n-- +migrate StatementEnd",
		"-- +migrate StatementBegin\nEXECUTE BLOCK AS BEGIN EXECUTE STATEMENT q'[RECREATE TABLE t (id INT); IN AUTONOMOUS TRANSACTION DO DELETE FROM t]'; END\n-- +migrate StatementEnd",
		"-- +migrate StatementBegin\nEXECUTE BLOCK AS BEGIN INSERT INTO audit_log VALUES ('IN AUTONOMOUS TRANSACTION DO'); END\n-- +migrate StatementEnd",
		"-- +migrate StatementBegin\nEXECUTE BLOCK AS BEGIN SELECT \"IN AUTONOMOUS TRANSACTION DO\" FROM legacy INTO :value; END\n-- +migrate StatementEnd",
	} {
		if findings := firebirdLint(t, up); len(findings) != 0 {
			t.Fatalf("opaque text invented findings: %v", findingRules(findings))
		}
	}
}

func TestFirebirdRulesUseSharedSuppressionAndDBMSRegistration(t *testing.T) {
	for _, id := range []string{"firebird-recreate-table", "firebird-autonomous-transaction"} {
		if !slices.Contains(migrate.LintRules(), id) {
			t.Fatalf("rule missing from registry: %s", id)
		}
	}
	for _, prefix := range []string{"-- +migrate Lint ignore=firebird-recreate-table\n", "-- +migrate DBMS postgres\n"} {
		if findings := firebirdLint(t, prefix+"RECREATE TABLE legacy (id INTEGER);"); len(findings) != 0 {
			t.Fatalf("suppression/filter ignored: %v", findingRules(findings))
		}
	}
	if findings := firebirdLint(t, "-- +migrate DBMS FIREBIRD\nRECREATE TABLE legacy (id INTEGER);"); !slices.Equal(findingRules(findings), []string{"firebird-recreate-table"}) {
		t.Fatalf("registered DBMS filter omitted native lint: %v", findingRules(findings))
	}
	for _, dialect := range []string{"postgres", "sqlite", "mysql", "redshift"} {
		findings, err := migrate.Lint(dialect, migrate.WithFS(fstest.MapFS{"1_recreate.sql": {Data: []byte("RECREATE TABLE legacy (id INTEGER);")}}))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range findings {
			if strings.HasPrefix(f.Rule, "firebird-") {
				t.Fatalf("Firebird rule leaked into %s", dialect)
			}
		}
	}
}

func TestFirebirdLintChecksExpandedStatementLists(t *testing.T) {
	findings, err := migrate.Lint("firebird", migrate.WithFS(fstest.MapFS{
		"1_expanded.sql": {Data: []byte("-- +migrate Up\n${operations}\n-- +migrate Down\nSELECT 1 FROM RDB$DATABASE;\n")},
	}), migrate.WithPlaceholders(map[string]string{
		"operations": "SELECT q'[RECREATE TABLE decoy (id INTEGER);]'; RECREATE TABLE legacy (id INTEGER); DELETE FROM legacy;",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := findingRules(findings); !slices.Equal(got, []string{"firebird-recreate-table", "unbounded-write"}) {
		t.Fatalf("expanded statements were omitted or quoted text inspected: %v", got)
	}
	for _, finding := range findings {
		if finding.Source != "1_expanded.sql" || finding.Version != "1" || finding.Statement != 1 {
			t.Fatalf("expanded statement lost original location: %+v", finding)
		}
	}
}
