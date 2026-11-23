// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird

import (
	"fmt"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/tableddl"
)

// Column describes one admitted scalar column in declaration order.
type Column struct {
	Name, Type string
	NotNull    bool
}

// Statement is a compiled local CREATE or DROP. SQL reconstructs the command
// from its validated structure instead of dispatching authored text.
type Statement struct {
	Table      string
	Columns    []Column
	PrimaryKey string
	isCreate   bool
}

const statementMaxColumns = tableddl.MaxColumns

var errStatementSyntax = fmt.Errorf("expected one local Firebird scalar CREATE TABLE with a single-column primary key, or DROP TABLE, without directives, expressions, options or conditionals: %w", migrate.ErrInvalidArgument)

var statementProfile = tableddl.Profile{
	Fold: strings.ToUpper, Identifier: statementIdentifier, Protected: statementProtected,
	Reserved: statementReserved, Type: statementType, MaxBytes: nativecatalog.MaxFileBytes,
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

func statementType(name string) bool {
	switch name {
	case "SMALLINT", "INTEGER", "BIGINT", "BOOLEAN", "DATE", "TIME", "TIMESTAMP":
		return true
	default:
		return false
	}
}

func statementIdentifier(name string) bool {
	if len(name) == 0 || len(name) > 63 {
		return false
	}
	for i, c := range []byte(name) {
		if !statementLetter(c) && c != '_' && (i == 0 || c != '$' && (c < '0' || c > '9')) {
			return false
		}
	}
	return true
}

func statementLetter(c byte) bool { return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' }

func statementProtected(name string) bool {
	upper := strings.ToUpper(name)
	return strings.HasPrefix(upper, "GOMIGRATE_") || strings.HasPrefix(upper, "RDB$") ||
		strings.HasPrefix(upper, "MON$") || strings.HasPrefix(upper, "SEC$") || strings.HasPrefix(upper, "SQL$")
}

// Firebird 5 Language Reference, Appendix C.1. Quoted keywords remain usable.
// Regular identifiers must start with an ASCII letter; quoted safe identifiers
// may additionally start with an underscore.
func statementReserved(name string) bool {
	if len(name) == 0 || !statementLetter(name[0]) {
		return true
	}
	switch strings.ToUpper(name) {
	case "ADD", "ADMIN", "ALL", "ALTER", "AND", "ANY", "AS", "AT", "AVG", "BEGIN", "BETWEEN", "BIGINT", "BINARY", "BIT_LENGTH", "BLOB", "BOOLEAN", "BOTH", "BY", "CASE", "CAST", "CHAR", "CHARACTER", "CHARACTER_LENGTH", "CHAR_LENGTH", "CHECK", "CLOSE", "COLLATE", "COLUMN", "COMMENT", "COMMIT", "CONNECT", "CONSTRAINT", "CORR", "COUNT", "COVAR_POP", "COVAR_SAMP", "CREATE", "CROSS", "CURRENT", "CURRENT_CONNECTION", "CURRENT_DATE", "CURRENT_ROLE", "CURRENT_TIME", "CURRENT_TIMESTAMP", "CURRENT_TRANSACTION", "CURRENT_USER", "CURSOR", "DATE", "DAY", "DEC", "DECFLOAT", "DECIMAL", "DECLARE", "DEFAULT", "DELETE", "DELETING", "DETERMINISTIC", "DISCONNECT", "DISTINCT", "DOUBLE", "DROP", "ELSE", "END", "ESCAPE", "EXECUTE", "EXISTS", "EXTERNAL", "EXTRACT", "FALSE", "FETCH", "FILTER", "FLOAT", "FOR", "FOREIGN", "FROM", "FULL", "FUNCTION", "GDSCODE", "GLOBAL", "GRANT", "GROUP", "HAVING", "HOUR", "IN", "INDEX", "INNER", "INSENSITIVE", "INSERT", "INSERTING", "INT", "INT128", "INTEGER", "INTO", "IS", "JOIN", "LATERAL", "LEADING", "LEFT", "LIKE", "LOCAL", "LOCALTIME", "LOCALTIMESTAMP", "LONG", "LOWER", "MAX", "MERGE", "MIN", "MINUTE", "MONTH", "NATIONAL", "NATURAL", "NCHAR", "NO", "NOT", "NULL", "NUMERIC", "OCTET_LENGTH", "OF", "OFFSET", "ON", "ONLY", "OPEN", "OR", "ORDER", "OUTER", "OVER", "PARAMETER", "PLAN", "POSITION", "POST_EVENT", "PRECISION", "PRIMARY", "PROCEDURE", "PUBLICATION", "RDB$DB_KEY", "RDB$ERROR", "RDB$GET_CONTEXT", "RDB$GET_TRANSACTION_CN", "RDB$RECORD_VERSION", "RDB$ROLE_IN_USE", "RDB$SET_CONTEXT", "RDB$SYSTEM_PRIVILEGE", "REAL", "RECORD_VERSION", "RECREATE", "RECURSIVE", "REFERENCES", "REGR_AVGX", "REGR_AVGY", "REGR_COUNT", "REGR_INTERCEPT", "REGR_R2", "REGR_SLOPE", "REGR_SXX", "REGR_SXY", "REGR_SYY", "RELEASE", "RESETTING", "RETURN", "RETURNING_VALUES", "RETURNS", "REVOKE", "RIGHT", "ROLLBACK", "ROW", "ROWS", "ROW_COUNT", "SAVEPOINT", "SCROLL", "SECOND", "SELECT", "SENSITIVE", "SET", "SIMILAR", "SMALLINT", "SOME", "SQLCODE", "SQLSTATE", "START", "STDDEV_POP", "STDDEV_SAMP", "SUM", "TABLE", "THEN", "TIME", "TIMESTAMP", "TIMEZONE_HOUR", "TIMEZONE_MINUTE", "TO", "TRAILING", "TRIGGER", "TRIM", "TRUE", "UNBOUNDED", "UNION", "UNIQUE", "UNKNOWN", "UPDATE", "UPDATING", "UPPER", "USER", "USING", "VALUE", "VALUES", "VARBINARY", "VARCHAR", "VARIABLE", "VARYING", "VAR_POP", "VAR_SAMP", "VIEW", "WHEN", "WHERE", "WHILE", "WINDOW", "WITH", "WITHOUT", "YEAR":
		return true
	default:
		return false
	}
}

// SQL validates the typed statement, including caller mutations, and emits
// canonical Firebird Dialect 3 SQL bound to its local quoted table name.
func (s Statement) SQL() (string, error) {
	if !s.definition().Valid(statementProfile) {
		return "", errStatementSyntax
	}
	return s.canonicalSQL(), nil
}

// canonicalSQL is used only for the already validated immutable catalog.
func (s Statement) canonicalSQL() string { return s.definition().Render("") }
