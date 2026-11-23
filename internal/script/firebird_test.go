// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package script

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

var firebird = Lexical{Firebird: true}

func TestFirebirdLiteralBoundaries(t *testing.T) {
	for _, literal := range []string{
		`q'[it's; -- not a comment]'`, `Q'{a';b}'`, `q'(a;b)'`, `q'<a;b>'`,
		`q'!a';b!'`, `q' a';b '`, `q''a;b''`, `_UTF8 q'[a';b]'`,
		`'it''s;fine'`, `'a\'`, `"a"";b"`,
	} {
		t.Run(literal, func(t *testing.T) {
			sql := "SELECT " + literal + "; SELECT 2;"
			want := []string{"SELECT " + literal, "SELECT 2"}
			if got := Split(sql, firebird); !reflect.DeepEqual(got, want) {
				t.Fatalf("Split = %#v, want %#v", got, want)
			}
			if _, err := Parse([]byte(sql), Up, firebird); err != nil {
				t.Fatal(err)
			}
		})
	}
	if got := Code(`SELECT q'[RECREATE TABLE private; it's]' /* comment */`, firebird); got != "SELECT ''  " {
		t.Fatalf("Code = %q", got)
	}
	// Firebird has neither Oracle's national NQ form nor Q inside an identifier.
	for _, sql := range []string{`SELECT nq'[a'; SELECT 2;`, `SELECT x$q'[a'; SELECT 2;`} {
		if got := Split(sql, firebird); len(got) != 2 {
			t.Fatalf("identifier prefix became a Q literal: %#v", got)
		}
	}
}

func TestFirebirdCommentsDoNotNest(t *testing.T) {
	sql := "/* outer /* inner */ SELECT 1; SELECT 2; -- ignored;\n"
	if got := Split(sql, firebird); len(got) != 2 || !strings.HasSuffix(got[0], "SELECT 1") {
		t.Fatalf("non-nested comments = %#v", got)
	}
	if got := Code(sql, firebird); strings.Contains(got, "inner") || !strings.Contains(got, "SELECT 1") {
		t.Fatalf("Code did not stop at first comment closer: %q", got)
	}
}

func TestFirebirdMultilineLiteralDirectivesAndChecksum(t *testing.T) {
	sql := "-- +migrate Up\nSELECT q'[literal  \n-- +migrate Down\n-- +goose StatementEnd\n-- +migrate Context secret\n]';\n-- +migrate Down\nSELECT 2;\n"
	sc, err := Parse([]byte(sql), Up, firebird)
	if err != nil {
		t.Fatal(err)
	}
	if len(sc.Up.Statements(firebird)) != 1 || len(sc.Down.Statements(firebird)) != 1 || !sc.Meta.Empty() {
		t.Fatalf("literal changed sections or metadata: %#v", sc)
	}
	changed, err := Parse([]byte(strings.Replace(sql, "literal  ", "literal ", 1)), Up, firebird)
	if err != nil || changed.Up.Checksum() == sc.Up.Checksum() {
		t.Fatalf("literal whitespace lost from checksum: %v", err)
	}
}

func TestFirebirdExplicitPSQLProtectsBodyComments(t *testing.T) {
	body := `EXECUTE BLOCK AS
BEGIN
  -- +migrate Down
  -- +migrate No Transaction
  -- +migrate Context private
  -- +goose StatementEnd
  BEGIN
    x = CASE WHEN 1 = 1 THEN 'END' ELSE q'[BEGIN; END]' END;
    -- +migrate StatementEnd
  END
  -- +migrate StatementEnd
END;`
	sql := "-- +migrate Up\n-- +migrate StatementBegin\n" + body + "\n-- +migrate StatementEnd\n-- +migrate Down\nSELECT 2;"
	sc, err := Parse([]byte(sql), Up, firebird)
	if err != nil {
		t.Fatal(err)
	}
	if got := sc.Up.Statements(firebird); !reflect.DeepEqual(got, []string{strings.TrimSuffix(body, ";")}) {
		t.Fatalf("PSQL split or changed: %#v", got)
	}
	if sc.NoTx || !sc.Meta.Empty() || len(sc.Down.Statements(firebird)) != 1 {
		t.Fatalf("body comment became a file directive: %#v", sc)
	}
	for _, header := range []string{"EXECUTE BLOCK AS", "CREATE OR ALTER PROCEDURE p AS", "ALTER TRIGGER t AS", "RECREATE FUNCTION f RETURNS INTEGER AS", "CREATE PACKAGE BODY p AS"} {
		t.Run(header, func(t *testing.T) {
			_, err := Parse([]byte(header+" BEGIN x = 1; END;"), Up, firebird)
			if !errors.Is(err, ErrFirebirdPSQL) {
				t.Fatalf("unwrapped PSQL error = %v", err)
			}
		})
	}
}

func TestFirebirdRejectsClientTerminatorsAndOpenTokens(t *testing.T) {
	for _, sql := range []string{
		"SET TERM ^ ;", "/* header */ sEt/**/TeRm ^ ;", "SELECT 1; SET TERM ; ^",
		"-- +migrate StatementBegin\nSET TERM ^ ;\nEXECUTE BLOCK AS BEGIN END\n-- +migrate StatementEnd",
	} {
		if _, err := Parse([]byte(sql), Up, firebird); !errors.Is(err, ErrFirebirdTerm) {
			t.Fatalf("client terminator accepted, %q: %v", sql, err)
		}
	}
	for _, sql := range []string{"SELECT 'open", `SELECT "open`, "SELECT q'[open", "/* open"} {
		if _, err := Parse([]byte(sql), Up, firebird); !errors.Is(err, ErrFirebirdToken) {
			t.Fatalf("open token accepted, %q: %v", sql, err)
		}
	}
	if _, err := Parse([]byte("SELECT q'\nbody\n';"), Up, firebird); !errors.Is(err, ErrFirebirdQDelimiter) {
		t.Fatalf("newline Q delimiter error = %v", err)
	}
	for _, sql := range []string{`SELECT q'[SET TERM ^ ;]'`, `SELECT 'SET TERM ^ ;'`, `SELECT "column; SET TERM anything" FROM t`, "/* SET TERM ^ ; */ SELECT 1"} {
		if _, err := Parse([]byte(sql), Up, firebird); err != nil {
			t.Fatalf("opaque client command rejected: %v", err)
		}
	}
}

func TestFirebirdExplicitBlockHasOneStatement(t *testing.T) {
	for _, body := range []string{
		"SELECT 1 FROM RDB$DATABASE; RECREATE TABLE legacy(id INTEGER);",
		"SELECT 1; EXECUTE BLOCK AS BEGIN x = 1; END;",
		"EXECUTE BLOCK AS BEGIN x = 1; END; RECREATE TABLE legacy(id INTEGER);",
		"EXECUTE BLOCK AS BEGIN x = 1; END; EXECUTE BLOCK AS BEGIN x = 2; END;",
	} {
		sql := "-- +migrate StatementBegin\n" + body + "\n-- +migrate StatementEnd"
		if _, err := Parse([]byte(sql), Up, firebird); !errors.Is(err, ErrFirebirdBlock) {
			t.Fatalf("multiple statements accepted: %q: %v", body, err)
		}
	}
}

func TestFirebirdSingleRoutineDeclarationsAndLocalBodies(t *testing.T) {
	for _, body := range []string{
		"ALTER PROCEDURE p ALTER SQL SECURITY DEFINER;",
		"CREATE FUNCTION f(i INTEGER) RETURNS INTEGER EXTERNAL NAME 'module!f' ENGINE UDR;",
		"SELECT CASE WHEN 1 = 1 THEN 2 ELSE 3 END FROM RDB$DATABASE;",
		"EXECUTE BLOCK AS\nDECLARE PROCEDURE p AS\nBEGIN\n SUSPEND;\nEND\nBEGIN\n EXECUTE PROCEDURE p;\nEND;",
	} {
		sql := "-- +migrate StatementBegin\n" + body + "\n-- +migrate StatementEnd"
		if sc, err := Parse([]byte(sql), Up, firebird); err != nil || len(sc.Up.Statements(firebird)) != 1 {
			t.Fatalf("valid single statement rejected: %q: %v", body, err)
		}
	}
}
