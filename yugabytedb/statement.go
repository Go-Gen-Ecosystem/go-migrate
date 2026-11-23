// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package yugabytedb

import (
	"fmt"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/tableddl"
)

// Column describes one scalar YSQL column in declaration order.
// Type is the canonical built-in type spelling. SQL qualifies every type through
// pg_catalog; user-defined types and domains are outside this catalog profile.
type Column struct {
	Name, Type string
	NotNull    bool
}

// Statement is a compiled local CREATE or DROP TABLE. The single-column primary
// key retains YSQL's default sharding semantics; no ordering or placement option
// is invented. SQL reconstructs qualified SQL from validated structure.
type Statement struct {
	Table      string
	Columns    []Column
	PrimaryKey string
	isCreate   bool
}

var errStatementSyntax = fmt.Errorf("expected one local YSQL scalar CREATE TABLE with a single-column primary key, or DROP TABLE, without directives, expressions, options or conditionals: %w", migrate.ErrInvalidArgument)

var statementProfile = tableddl.Profile{
	Fold: strings.ToLower, Identifier: statementIdentifier, Protected: statementProtected,
	Reserved: statementReserved, Type: statementType, NestedComments: true, MaxBytes: nativecatalog.MaxFileBytes,
}

func compileStatement(input string) (Statement, error) {
	profile := statementProfile
	profile.Type = func(name string) bool { canonical, _ := builtinType(name); return canonical != "" }
	parsed, ok := tableddl.Parse[Column](input, profile)
	if !ok {
		return Statement{}, errStatementSyntax
	}
	for i := range parsed.Columns {
		parsed.Columns[i].Type, _ = builtinType(parsed.Columns[i].Type)
	}
	out := Statement{Table: parsed.Table, Columns: parsed.Columns, PrimaryKey: parsed.PrimaryKey, isCreate: parsed.Create}
	if !out.valid() {
		return Statement{}, errStatementSyntax
	}
	return out, nil
}

func (s Statement) definition() tableddl.Definition[Column] {
	return tableddl.Definition[Column]{Table: s.Table, Columns: s.Columns, PrimaryKey: s.PrimaryKey, Create: s.isCreate}
}

func (s Statement) valid() bool {
	if !s.definition().Valid(statementProfile) || reservedObject(s.Table) {
		return false
	}
	for _, column := range s.Columns {
		if reservedColumn(column.Name) {
			return false
		}
	}
	return true
}

// builtinType is the single admitted-type authority for parsing, validation and
// rendering: every alias group names both its display spelling and physical type.
func builtinType(name string) (canonical, sql string) {
	switch name {
	case "SMALLINT", "INT2":
		return "SMALLINT", `pg_catalog."int2"`
	case "INTEGER", "INT", "INT4":
		return "INTEGER", `pg_catalog."int4"`
	case "BIGINT", "INT8":
		return "BIGINT", `pg_catalog."int8"`
	case "BOOLEAN", "BOOL":
		return "BOOLEAN", `pg_catalog."bool"`
	case "REAL", "FLOAT4":
		return "REAL", `pg_catalog."float4"`
	case "FLOAT8":
		return "FLOAT8", `pg_catalog."float8"`
	case "TEXT":
		return "TEXT", `pg_catalog."text"`
	case "BYTEA":
		return "BYTEA", `pg_catalog."bytea"`
	case "UUID":
		return "UUID", `pg_catalog."uuid"`
	case "DATE":
		return "DATE", `pg_catalog."date"`
	case "TIME":
		return "TIME", `pg_catalog."time"`
	case "TIMESTAMP":
		return "TIMESTAMP", `pg_catalog."timestamp"`
	case "TIMESTAMPTZ":
		return "TIMESTAMPTZ", `pg_catalog."timestamptz"`
	default:
		return "", ""
	}
}

func statementType(name string) bool {
	canonical, _ := builtinType(name)
	return name != "" && canonical == name
}

func statementIdentifier(name string) bool {
	if len(name) == 0 || len(name) > 63 {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}
func statementProtected(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), "gomigrate_")
}
func reservedObject(name string) bool {
	n := strings.ToLower(name)
	return strings.HasPrefix(n, "pg_") || strings.HasPrefix(n, "yb_") || statementProtected(n)
}
func reservedColumn(name string) bool {
	switch strings.ToLower(name) {
	case "oid", "tableoid", "xmin", "cmin", "xmax", "cmax", "ctid", "ybctid":
		return true
	default:
		return false
	}
}

// YSQL 2026.1.3.0 reserved and type/function-name keyword categories cannot
// name a bare table or column. Quoted keywords remain available. Verified against
// src/postgres/src/include/parser/kwlist.h at upstream commit
// f2635f5b064c1a8271e432401fbf3809cada776d.
func statementReserved(name string) bool {
	switch strings.ToUpper(name) {
	case "ALL", "ANALYSE", "ANALYZE", "AND", "ANY", "ARRAY", "AS", "ASC", "ASYMMETRIC", "AUTHORIZATION", "BINARY", "BOTH", "CASE", "CAST", "CHECK", "COLLATE", "COLLATION", "COLUMN", "CONCURRENTLY", "CONSTRAINT", "CREATE", "CROSS", "CURRENT_CATALOG", "CURRENT_DATE", "CURRENT_ROLE", "CURRENT_SCHEMA", "CURRENT_TIME", "CURRENT_TIMESTAMP", "CURRENT_USER", "DEFAULT", "DEFERRABLE", "DESC", "DISTINCT", "DO", "ELSE", "END", "EXCEPT", "FALSE", "FETCH", "FOR", "FOREIGN", "FREEZE", "FROM", "FULL", "GRANT", "GROUP", "HAVING", "ILIKE", "IN", "INITIALLY", "INNER", "INTERSECT", "INTO", "IS", "ISNULL", "JOIN", "LATERAL", "LEADING", "LEFT", "LIKE", "LIMIT", "LOCALTIME", "LOCALTIMESTAMP", "NATURAL", "NONCONCURRENTLY", "NOT", "NOTNULL", "NULL", "OFFSET", "ON", "ONLY", "OR", "ORDER", "OUTER", "OVERLAPS", "PLACING", "PRIMARY", "REFERENCES", "RETURNING", "RIGHT", "SELECT", "SESSION_USER", "SIMILAR", "SOME", "SYMMETRIC", "TABLE", "TABLESAMPLE", "THEN", "TO", "TRAILING", "TRUE", "UNION", "UNIQUE", "USER", "USING", "VARIADIC", "VERBOSE", "WHEN", "WHERE", "WINDOW", "WITH":
		return true
	default:
		return false
	}
}

// SQL binds a validated statement to an explicit application schema, independent
// of search_path, including all admitted built-in type spellings. System and
// coordinator namespaces and caller mutations fail closed. This renders SQL
// only; it does not execute or certify an installation.
func (s Statement) SQL(schema string) (string, error) {
	if !statementIdentifier(schema) || reservedObject(schema) || strings.EqualFold(schema, "information_schema") || !s.valid() {
		return "", errStatementSyntax
	}
	return s.definition().RenderWithTypes(`"`+schema+`".`, typeSQL), nil
}
func (s Statement) canonicalSQL() string { return s.definition().RenderWithTypes("", typeSQL) }

func typeSQL(name string) string {
	_, sql := builtinType(name)
	return sql
}
