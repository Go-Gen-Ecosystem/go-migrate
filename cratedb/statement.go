// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cratedb

import (
	"fmt"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/pgwirename"
	"github.com/go-gen-ecosystem/go-migrate/internal/tableddl"
)

// Column describes an admitted scalar column in declaration order.
type Column struct {
	Name, Type string
	NotNull    bool
}

// Statement is one compiled CREATE or DROP. This conservative profile accepts
// ASCII names and preserves exact schema and quoted table/column case;
// all identifiers are limited to 63 bytes and columns to 256. It deliberately
// excludes names starting with an underscore and migration-control prefixes.
// Only integer or TEXT columns may be the single-column primary key.
type Statement struct {
	Table      string
	Columns    []Column
	PrimaryKey string
	isCreate   bool
}

var errStatementSyntax = fmt.Errorf("expected one local CrateDB scalar CREATE TABLE with a single integer or TEXT primary key, or DROP TABLE, without directives, expressions, options or conditionals: %w", migrate.ErrInvalidArgument)

var statementProfile = tableddl.Profile{
	Fold: strings.ToLower, Identifier: pgwirename.ValidIdentifier,
	Protected: statementProtected, Reserved: statementReserved,
	Type: statementType, MaxBytes: nativecatalog.MaxFileBytes,
}

func compileStatement(input string) (Statement, error) {
	profile := statementProfile
	profile.Type = func(name string) bool { return canonicalType(name) != "" }
	parsed, ok := tableddl.Parse[Column](input, profile)
	if !ok {
		return Statement{}, errStatementSyntax
	}
	for i := range parsed.Columns {
		parsed.Columns[i].Type = canonicalType(parsed.Columns[i].Type)
	}
	s := Statement{Table: parsed.Table, Columns: parsed.Columns, PrimaryKey: parsed.PrimaryKey, isCreate: parsed.Create}
	if !s.valid() {
		return Statement{}, errStatementSyntax
	}
	return s, nil
}

func (s Statement) definition() tableddl.Definition[Column] {
	return tableddl.Definition[Column]{Table: s.Table, Columns: s.Columns, PrimaryKey: s.PrimaryKey, Create: s.isCreate}
}

func (s Statement) valid() bool {
	if !s.definition().Valid(statementProfile) || !relationIdentifier(s.Table) {
		return false
	}
	if s.isCreate {
		for _, c := range s.Columns {
			if c.Name == s.PrimaryKey {
				switch c.Type {
				case "BYTE", "SMALLINT", "INTEGER", "BIGINT", "TEXT":
				default:
					return false
				}
			}
		}
	}
	return true
}

// Admitted single-token types and aliases follow CrateDB's own type semantics:
// FLOAT is REAL, DOUBLE/FLOAT8 is DOUBLE PRECISION, and TIMESTAMP is WITHOUT
// TIME ZONE. No PostgreSQL catalog-qualified type is synthesized.
// https://cratedb.com/docs/crate/reference/en/latest/general/ddl/data-types.html#type-aliases
func canonicalType(name string) string {
	switch name {
	case "BYTE", "BOOLEAN", "TEXT", "TIMESTAMP", "TIMESTAMPTZ":
		return name
	case "SMALLINT", "SHORT", "INT2":
		return "SMALLINT"
	case "INTEGER", "INT", "INT4":
		return "INTEGER"
	case "BIGINT", "LONG", "INT8":
		return "BIGINT"
	case "REAL", "FLOAT", "FLOAT4":
		return "REAL"
	case "DOUBLE", "FLOAT8":
		return "DOUBLE"
	case "STRING", "VARCHAR":
		return "TEXT"
	default:
		return ""
	}
}

func statementType(name string) bool { return name != "" && canonicalType(name) == name }

func statementProtected(name string) bool {
	return strings.HasPrefix(name, "_") || strings.HasPrefix(strings.ToLower(name), "gomigrate_")
}

func relationIdentifier(name string) bool {
	return pgwirename.ValidIdentifier(name) && !statementProtected(name)
}

func validSchema(schema string) bool {
	if !relationIdentifier(schema) || strings.HasPrefix(strings.ToLower(schema), "pg_") {
		return false
	}
	switch strings.ToLower(schema) {
	case "blob", "sys", "information_schema":
		return false
	default:
		return true
	}
}

// CrateDB's reserved-keyword list plus type names. Quoting bypasses keyword
// classification, while the independent name-shape protections still apply.
// https://cratedb.com/docs/crate/reference/en/latest/sql/general/lexical-structure.html
func statementReserved(name string) bool {
	if canonicalType(strings.ToUpper(name)) != "" {
		return true
	}
	switch strings.ToUpper(name) {
	case "ADD", "ALL", "ALTER", "AND", "ANY", "ARRAY", "AS", "ASC", "BETWEEN", "BY", "CALLED", "CASE", "CAST", "COLUMN", "CONSTRAINT", "COSTS", "CREATE", "CROSS", "CURRENT_CATALOG", "CURRENT_DATE", "CURRENT_ROLE", "CURRENT_TIME", "CURRENT_TIMESTAMP", "CURRENT_USER", "DEFAULT", "DELETE", "DENY", "DESC", "DESCRIBE", "DIRECTORY", "DISTINCT", "DROP", "ELSE", "END", "ESCAPE", "EXCEPT", "EXISTS", "EXTRACT", "FALSE", "FIRST", "FOR", "FROM", "FULL", "FUNCTION", "GRANT", "GROUP", "HAVING", "IF", "IN", "INDEX", "INNER", "INPUT", "INSERT", "INTERSECT", "INTO", "IS", "JOIN", "LAST", "LEFT", "LIKE", "LIMIT", "MATCH", "NATURAL", "NOT", "NULL", "NULLS", "OBJECT", "OFFSET", "ON", "OR", "ORDER", "OUTER", "PERSISTENT", "RECURSIVE", "RESET", "RETURNS", "REVOKE", "RIGHT", "SELECT", "SESSION_USER", "SET", "SOME", "STRATIFY", "TABLE", "THEN", "TRANSIENT", "TRUE", "TRY_CAST", "UNBOUNDED", "UNION", "UPDATE", "USER", "USING", "WHEN", "WHERE", "WITH", "BIT", "CHAR", "CHARACTER", "DATE", "DECIMAL", "FLOAT_VECTOR", "GEO_POINT", "GEO_SHAPE", "IP", "NAME", "NUMERIC", "REGCLASS", "REGPROC", "REGTYPE", "ROW", "TIME", "TIMETZ", "UUID":
		return true
	default:
		return false
	}
}

// SQL reconstructs canonical CrateDB SQL bound to an explicit application
// schema. The schema is its exact case-sensitive name, without quote delimiters.
// Table/schema creation, deployment defaults and completion are not certified.
// https://cratedb.com/docs/crate/reference/en/latest/general/ddl/create-table.html#schemas
func (s Statement) SQL(schema string) (string, error) {
	if !validSchema(schema) || !s.valid() {
		return "", errStatementSyntax
	}
	return s.definition().Render(`"` + schema + `".`), nil
}

func (s Statement) canonicalSQL() string { return s.definition().Render("") }
