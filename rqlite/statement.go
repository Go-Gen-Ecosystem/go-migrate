// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite

import (
	"fmt"
	"regexp"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/tableddl"
)

// Column is one admitted SQLite scalar column in declaration order.
type Column struct {
	Name, Type string
	NotNull    bool
}

// Statement is a compiled CREATE or DROP in SQLite's main database. The
// profile admits at most 256 columns and bounded ASCII identifiers, canonicalized
// to lowercase even when quoted. Only INTEGER or TEXT may be the primary key;
// its emitted column is always NOT NULL. SQL revalidates caller-mutated copies.
type Statement struct {
	Table      string
	Columns    []Column
	PrimaryKey string
	isCreate   bool
}

var errStatementSyntax = fmt.Errorf("expected one SQLite main-database CREATE TABLE with INTEGER, TEXT, REAL or BLOB columns and one INTEGER or TEXT primary key, or matching DROP TABLE, without directives, expressions, options or conditionals: %w", migrate.ErrInvalidArgument)

var directive = regexp.MustCompile(`(?i)(?:--|/\*)\s*(?:\+(?:migrate|goose)\b|liquibase\s+formatted\s+sql\b)`)

var statementProfile = tableddl.Profile{
	Fold: asciiFold, Identifier: validIdentifier, Protected: protectedName,
	Reserved: reservedName, Type: scalarType, MaxBytes: nativecatalog.MaxFileBytes,
	FoldQuotedIdentifiers: true,
}

// SQLite folds only ASCII letters when comparing identifiers. Lowercasing the
// identifiers also folds quoted names and table-level PK references. Unicode
// is preserved here so the parser rejects it, rather than
// accidentally accepting a Unicode character whose lowercase form is ASCII.
func asciiFold(input string) string {
	return strings.Map(func(c rune) rune {
		if c >= 'A' && c <= 'Z' {
			return c + ('a' - 'A')
		}
		return c
	}, input)
}

func compileStatement(input string) (Statement, error) {
	if len(input) > nativecatalog.MaxFileBytes || directive.MatchString(input) {
		return Statement{}, errStatementSyntax
	}
	parsed, ok := tableddl.Parse[Column](input, statementProfile)
	if !ok {
		return Statement{}, errStatementSyntax
	}
	s := Statement{Table: parsed.Table, Columns: parsed.Columns, PrimaryKey: parsed.PrimaryKey, isCreate: parsed.Create}
	if !s.valid() {
		return Statement{}, errStatementSyntax
	}
	return s, nil
}

func validIdentifier(name string) bool {
	if len(name) == 0 || len(name) > 63 {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if c != '_' && (c < 'a' || c > 'z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func protectedName(name string) bool {
	n := asciiFold(name)
	if strings.HasPrefix(n, "sqlite_") || strings.HasPrefix(n, "gomigrate_") || strings.HasPrefix(n, "pragma_") {
		return true
	}
	switch n {
	case "main", "temp", "rowid", "_rowid_", "oid":
		return true
	default:
		return false
	}
}

func scalarType(name string) bool {
	switch name {
	case "INTEGER", "TEXT", "REAL", "BLOB":
		return true
	default:
		return false
	}
}

// The conservative grammar requires double quotes for SQLite's complete
// documented keyword set, plus its admitted scalar type names. It does not
// reproduce SQLite's contextual exceptions for some unquoted keyword names.
// https://www.sqlite.org/lang_keywords.html
func reservedName(name string) bool {
	switch strings.ToUpper(name) {
	case "ABORT", "ACTION", "ADD", "AFTER", "ALL", "ALTER", "ALWAYS", "ANALYZE", "AND", "AS", "ASC", "ATTACH", "AUTOINCREMENT", "BEFORE", "BEGIN", "BETWEEN", "BY", "CASCADE", "CASE", "CAST", "CHECK", "COLLATE", "COLUMN", "COMMIT", "CONFLICT", "CONSTRAINT", "CREATE", "CROSS", "CURRENT", "CURRENT_DATE", "CURRENT_TIME", "CURRENT_TIMESTAMP", "DATABASE", "DEFAULT", "DEFERRABLE", "DEFERRED", "DELETE", "DESC", "DETACH", "DISTINCT", "DO", "DROP", "EACH", "ELSE", "END", "ESCAPE", "EXCEPT", "EXCLUDE", "EXCLUSIVE", "EXISTS", "EXPLAIN", "FAIL", "FILTER", "FIRST", "FOLLOWING", "FOR", "FOREIGN", "FROM", "FULL", "GENERATED", "GLOB", "GROUP", "GROUPS", "HAVING", "IF", "IGNORE", "IMMEDIATE", "IN", "INDEX", "INDEXED", "INITIALLY", "INNER", "INSERT", "INSTEAD", "INTERSECT", "INTO", "IS", "ISNULL", "JOIN", "KEY", "LAST", "LEFT", "LIKE", "LIMIT", "MATCH", "MATERIALIZED", "NATURAL", "NO", "NOT", "NOTHING", "NOTNULL", "NULL", "NULLS", "OF", "OFFSET", "ON", "OR", "ORDER", "OTHERS", "OUTER", "OVER", "PARTITION", "PLAN", "PRAGMA", "PRECEDING", "PRIMARY", "QUERY", "RAISE", "RANGE", "RECURSIVE", "REFERENCES", "REGEXP", "REINDEX", "RELEASE", "RENAME", "REPLACE", "RESTRICT", "RETURNING", "RIGHT", "ROLLBACK", "ROW", "ROWS", "SAVEPOINT", "SELECT", "SET", "TABLE", "TEMP", "TEMPORARY", "THEN", "TIES", "TO", "TRANSACTION", "TRIGGER", "UNBOUNDED", "UNION", "UNIQUE", "UPDATE", "USING", "VACUUM", "VALUES", "VIEW", "VIRTUAL", "WHEN", "WHERE", "WINDOW", "WITH", "WITHOUT", "INTEGER", "TEXT", "REAL", "BLOB":
		return true
	default:
		return false
	}
}

func (s Statement) definition() tableddl.Definition[Column] {
	return tableddl.Definition[Column]{Table: s.Table, Columns: s.Columns, PrimaryKey: s.PrimaryKey, Create: s.isCreate}
}

func (s Statement) valid() bool {
	if !s.definition().Valid(statementProfile) {
		return false
	}
	for _, c := range s.Columns {
		if c.Name == s.PrimaryKey && c.Type != "INTEGER" && c.Type != "TEXT" {
			return false
		}
	}
	return true
}

// SQL reconstructs canonical SQL explicitly bound to SQLite's main database.
// It certifies only this conservative syntax, not rqlite request semantics.
func (s Statement) SQL() (string, error) {
	if !s.valid() {
		return "", errStatementSyntax
	}
	return s.definition().Render(`"main".`), nil
}

func (s Statement) canonicalSQL() string { return s.definition().Render("") }
