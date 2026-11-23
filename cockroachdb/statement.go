// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"fmt"
	"strings"
	"unicode/utf8"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/script"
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

const statementMaxColumns = 256

var errStatementSyntax = fmt.Errorf("expected one local scalar CREATE TABLE with a single-column primary key, or DROP TABLE, without directives, expressions, options or conditionals: %w", migrate.ErrInvalidArgument)

func compileStatement(input string) (Statement, error) {
	if len(input) > nativecatalog.MaxFileBytes || !utf8.ValidString(input) || strings.IndexByte(input, 0) >= 0 {
		return Statement{}, errStatementSyntax
	}
	p := statementParser{remaining: input}
	p.advance()
	var out Statement
	switch {
	case p.take("CREATE"):
		out.isCreate = true
		if !p.take("TABLE") {
			return Statement{}, errStatementSyntax
		}
		name, ok := p.identifier()
		if !ok || !p.take("(") {
			return Statement{}, errStatementSyntax
		}
		out.Table = name
		if !p.columns(&out) {
			return Statement{}, errStatementSyntax
		}
	case p.take("DROP"):
		if !p.take("TABLE") {
			return Statement{}, errStatementSyntax
		}
		name, ok := p.identifier()
		if !ok {
			return Statement{}, errStatementSyntax
		}
		out.Table = name
	default:
		return Statement{}, errStatementSyntax
	}
	p.take(";")
	if p.bad || p.current != "" || !out.valid() {
		return Statement{}, errStatementSyntax
	}
	return out, nil
}

type statementParser struct {
	remaining, current string
	bad                bool
}

func (p *statementParser) advance() {
	p.current = ""
	for !p.bad {
		p.remaining = strings.TrimLeft(p.remaining, " \t\r\n\f\v")
		switch {
		case strings.HasPrefix(p.remaining, "--"):
			end := strings.IndexAny(p.remaining, "\r\n")
			if end < 0 {
				end = len(p.remaining)
			}
			fields := strings.Fields(p.remaining[2:end])
			if len(fields) > 0 && (strings.EqualFold(fields[0], "+migrate") || strings.EqualFold(fields[0], "+goose")) {
				p.bad = true
				return
			}
			p.remaining = p.remaining[end:]
		case strings.HasPrefix(p.remaining, "/*"):
			depth, i := 1, 2
			for i < len(p.remaining) && depth != 0 {
				switch {
				case strings.HasPrefix(p.remaining[i:], "/*"):
					depth++
					i += 2
				case strings.HasPrefix(p.remaining[i:], "*/"):
					depth--
					i += 2
				default:
					i++
				}
			}
			if depth != 0 {
				p.bad = true
				return
			}
			p.remaining = p.remaining[i:]
		default:
			p.current, p.remaining = script.PostgresToken(p.remaining)
			for i := range len(p.current) {
				if p.current[i] >= utf8.RuneSelf {
					p.bad = true
					p.current = ""
					break
				}
			}
			return
		}
	}
}

func (p *statementParser) take(token string) bool {
	if p.bad || !strings.EqualFold(p.current, token) {
		return false
	}
	p.advance()
	return true
}

func (p *statementParser) identifier() (string, bool) {
	name := p.current
	quoted := len(name) >= 2 && name[0] == '"' && name[len(name)-1] == '"'
	if quoted {
		name = name[1 : len(name)-1]
	} else {
		if statementReserved(name) {
			return "", false
		}
		name = strings.ToLower(name)
	}
	if p.bad || !statementIdentifier(name) || statementProtected(name) {
		return "", false
	}
	p.advance()
	return strings.Clone(name), true
}

func (p *statementParser) columns(out *Statement) bool {
	for {
		if p.take("PRIMARY") {
			if out.PrimaryKey != "" || len(out.Columns) == 0 || !p.take("KEY") || !p.take("(") {
				return false
			}
			name, ok := p.identifier()
			if !ok || !p.take(")") || !p.take(")") {
				return false
			}
			out.PrimaryKey = name
			break
		}
		name, ok := p.identifier()
		if !ok || len(out.Columns) >= statementMaxColumns {
			return false
		}
		typeName := strings.Clone(strings.ToUpper(p.current))
		if !statementType(typeName) {
			return false
		}
		p.advance()
		column := Column{Name: name, Type: typeName}
		if !p.qualifiers(&column, &out.PrimaryKey) {
			return false
		}
		out.Columns = append(out.Columns, column)
		if p.take(")") {
			break
		}
		if !p.take(",") {
			return false
		}
	}
	for i := range out.Columns {
		if out.Columns[i].Name == out.PrimaryKey {
			out.Columns[i].NotNull = true
		}
	}
	return true
}

func (p *statementParser) qualifiers(column *Column, primary *string) bool {
	seenNull := false
	for {
		switch {
		case p.take("NOT"):
			if seenNull || !p.take("NULL") {
				return false
			}
			seenNull, column.NotNull = true, true
		case p.take("PRIMARY"):
			if *primary != "" || !p.take("KEY") {
				return false
			}
			*primary = column.Name
		default:
			return true
		}
	}
}

func statementType(name string) bool {
	switch name {
	case "UUID", "BOOL", "INT2", "INT4", "INT8", "FLOAT4", "FLOAT8", "STRING", "BYTES", "DATE", "TIME", "TIMESTAMP", "TIMESTAMPTZ":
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
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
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

func (s Statement) valid() bool {
	if !statementIdentifier(s.Table) || statementProtected(s.Table) {
		return false
	}
	if !s.isCreate {
		return len(s.Columns) == 0 && s.PrimaryKey == ""
	}
	if len(s.Columns) == 0 || len(s.Columns) > statementMaxColumns || s.PrimaryKey == "" {
		return false
	}
	primary := false
	seen := make(map[string]bool, len(s.Columns))
	for _, column := range s.Columns {
		if !statementIdentifier(column.Name) || statementProtected(column.Name) || !statementType(column.Type) || seen[column.Name] {
			return false
		}
		seen[column.Name] = true
		if column.Name == s.PrimaryKey {
			if !column.NotNull {
				return false
			}
			primary = true
		}
	}
	return primary
}

// SQL binds this statement to an explicit safe schema, independently of session
// search_path. It rejects malformed or caller-mutated typed statements.
func (s Statement) SQL(schema string) (string, error) {
	if !statementIdentifier(schema) || !s.valid() {
		return "", errStatementSyntax
	}
	return s.render(`"` + schema + `".`), nil
}

// canonicalSQL is used only for the already validated immutable catalog.
func (s Statement) canonicalSQL() string { return s.render("") }

func (s Statement) render(prefix string) string {
	name := prefix + `"` + s.Table + `"`
	if !s.isCreate {
		return "DROP TABLE " + name
	}
	var b strings.Builder
	b.WriteString("CREATE TABLE ")
	b.WriteString(name)
	b.WriteString(" (")
	for i, column := range s.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('"')
		b.WriteString(column.Name)
		b.WriteString(`" `)
		b.WriteString(column.Type)
		if column.NotNull {
			b.WriteString(" NOT NULL")
		}
	}
	b.WriteString(`, PRIMARY KEY ("`)
	b.WriteString(s.PrimaryKey)
	b.WriteString(`"))`)
	return b.String()
}
