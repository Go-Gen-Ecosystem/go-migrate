// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"fmt"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/cockroachname"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/tableddl"
)

// Column describes one admitted scalar column in declaration order.
type Column struct {
	Name, Type string
	NotNull    bool
}

// Statement is a compiled local CREATE or DROP. SQL reconstructs the command
// from its validated structure; the authored text is never used for dispatch.
type Statement struct {
	Table      string
	Columns    []Column
	PrimaryKey string
	isCreate   bool
}

const statementMaxColumns = tableddl.MaxColumns

var errStatementSyntax = fmt.Errorf("expected one local scalar CREATE TABLE with a single-column primary key, or DROP TABLE, without directives, expressions, options or conditionals: %w", migrate.ErrInvalidArgument)

var statementProfile = tableddl.Profile{
	Fold: strings.ToLower, Identifier: statementIdentifier, Protected: statementProtected,
	Reserved: statementReserved, Type: statementType, NestedComments: true,
	MaxBytes: nativecatalog.MaxFileBytes,
}

func compileStatement(input string) (Statement, error) {
	parsed, ok := tableddl.Parse[Column](input, statementProfile)
	if !ok {
		return Statement{}, errStatementSyntax
	}
	return Statement{Table: parsed.Table, Columns: parsed.Columns, PrimaryKey: parsed.PrimaryKey, isCreate: parsed.Create}, nil
}

func (s Statement) definition() tableddl.Definition[Column] {
	return tableddl.Definition[Column]{Table: s.Table, Columns: s.Columns, PrimaryKey: s.PrimaryKey, Create: s.isCreate}
}

func (s Statement) valid() bool { return s.definition().Valid(statementProfile) }

func statementType(name string) bool {
	switch name {
	case "UUID", "BOOL", "INT2", "INT4", "INT8", "FLOAT4", "FLOAT8", "STRING", "BYTES", "DATE", "TIME", "TIMESTAMP", "TIMESTAMPTZ":
		return true
	default:
		return false
	}
}

func statementIdentifier(name string) bool {
	return cockroachname.ValidIdentifier(name)
}

func statementProtected(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), "gomigrate_")
}

// CockroachDB 25.4 parser reserved_keyword/type_func_name_keyword categories.
// Quoted keywords remain usable because all emitted names are quoted.
func statementReserved(name string) bool {
	switch strings.ToUpper(name) {
	case "ALL", "ANALYSE", "ANALYZE", "AND", "ANY", "ARRAY", "AS", "ASC", "ASYMMETRIC", "AUTHORIZATION", "BOTH", "CASE", "CAST", "CHECK", "COLLATE", "COLLATION", "COLUMN", "CONCURRENTLY", "CONSTRAINT", "CREATE", "CROSS", "CURRENT_CATALOG", "CURRENT_DATE", "CURRENT_ROLE", "CURRENT_SCHEMA", "CURRENT_TIME", "CURRENT_TIMESTAMP", "CURRENT_USER", "DEFAULT", "DEFERRABLE", "DESC", "DISTINCT", "DO", "ELSE", "END", "EXCEPT", "FALSE", "FAMILY", "FETCH", "FOR", "FOREIGN", "FROM", "FULL", "GRANT", "GROUP", "HAVING", "ILIKE", "IN", "INDEX", "INITIALLY", "INNER", "INTERSECT", "INTO", "IS", "ISNULL", "JOIN", "LATERAL", "LEADING", "LEFT", "LIKE", "LIMIT", "LOCALTIME", "LOCALTIMESTAMP", "NATURAL", "NONE", "NOT", "NOTNULL", "NULL", "OFFSET", "ON", "ONLY", "OR", "ORDER", "OUTER", "OVERLAPS", "PLACING", "PRIMARY", "REFERENCES", "RETURNING", "RIGHT", "SELECT", "SESSION_USER", "SIMILAR", "SOME", "SYMMETRIC", "TABLE", "THEN", "TO", "TRAILING", "TRUE", "UNION", "UNIQUE", "USER", "USING", "VARIADIC", "WHEN", "WHERE", "WINDOW", "WITH":
		return true
	default:
		return false
	}
}

// SQL binds this statement to an explicit safe schema, independently of session
// search_path. It rejects malformed or caller-mutated typed statements.
func (s Statement) SQL(schema string) (string, error) {
	if !statementIdentifier(schema) || !s.valid() {
		return "", errStatementSyntax
	}
	return s.definition().Render(`"` + schema + `".`), nil
}

// canonicalSQL is used only for the already validated immutable catalog.
func (s Statement) canonicalSQL() string { return s.definition().Render("") }
