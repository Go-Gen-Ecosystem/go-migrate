// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cloudspannerecosystem/memefish"
	"github.com/cloudspannerecosystem/memefish/ast"
	"github.com/cloudspannerecosystem/memefish/token"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
)

// Column is one ordered GoogleSQL scalar declaration. Length is -1 for MAX,
// positive for a decimal-bounded STRING/BYTES, and zero for all other admitted types.
// NotNull records the authored constraint, including for primary-key columns.
type Column struct {
	Name, Type string
	Length     int64
	NotNull    bool
}

// KeyPart retains a primary-key column and its physical ordering.
type KeyPart struct {
	Name       string
	Descending bool
}

// Statement is a bounded default-schema CREATE or DROP. SQL reconstructs its
// canonical form from validated fields. The preserve-DDL profile also retains
// the approved source text for Up. This metadata describes schema, not identity.
type Statement struct {
	Table       string
	Columns     []Column
	PrimaryKey  []KeyPart
	isCreate    bool
	authoredSQL string
}

const maxTableColumns = 256
const maxPrimaryKeyColumns = 16

var errTableStatement = fmt.Errorf("expected one default-schema GoogleSQL scalar CREATE TABLE with trailing PRIMARY KEY or matching DROP TABLE, without directives, expressions, options or conditionals: %w", migrate.ErrInvalidArgument)

func compileStatement(input string) (Statement, error) {
	return compileSource(input, Marked)
}

func compileSource(input string, mode OwnershipMode) (Statement, error) {
	if len(input) > nativecatalog.MaxFileBytes || !utf8.ValidString(input) {
		return Statement{}, errTableStatement
	}
	input = strings.TrimPrefix(input, "\ufeff")
	// One bounded lexer pass also inspects actual comments, not identifier/string
	// contents. It limits nesting before the general-purpose AST parser runs.
	if !admitLexical(input) {
		return Statement{}, errTableStatement
	}
	ddls, err := memefish.ParseDDLs("", input)
	if err != nil || len(ddls) != 1 {
		return Statement{}, errTableStatement
	}
	out, err := compileDDL(ddls[0])
	if err == nil && out.isCreate && mode == PreserveDDL {
		out.authoredSQL = submissionText(input)
	}
	return out, err
}

func compileDDL(ddl ast.DDL) (Statement, error) {
	var out Statement
	switch node := ddl.(type) {
	case *ast.CreateTable:
		if node.IfNotExists || len(node.TableConstraints) != 0 || len(node.Synonyms) != 0 || node.Cluster != nil || node.RowDeletionPolicy != nil || node.Options != nil || node.PrimaryKeys == nil {
			return Statement{}, errTableStatement
		}
		name, ok := localTableName(node.Name)
		if !ok {
			return Statement{}, errTableStatement
		}
		out = Statement{Table: name, isCreate: true}
		if len(node.Columns) == 0 || len(node.Columns) > maxTableColumns || len(node.PrimaryKeys) == 0 || len(node.PrimaryKeys) > maxPrimaryKeyColumns {
			return Statement{}, errTableStatement
		}
		out.Columns = make([]Column, 0, len(node.Columns))
		for _, column := range node.Columns {
			if column == nil || column.Name == nil || column.PrimaryKey || column.DefaultSemantics != nil || column.PlacementKey != nil || !column.Hidden.Invalid() || column.Options != nil {
				return Statement{}, errTableStatement
			}
			typ, length, ok := columnType(column.Type)
			if !ok {
				return Statement{}, errTableStatement
			}
			out.Columns = append(out.Columns, Column{Name: strings.Clone(column.Name.Name), Type: typ, Length: length, NotNull: column.NotNull})
		}
		out.PrimaryKey = make([]KeyPart, 0, len(node.PrimaryKeys))
		for _, key := range node.PrimaryKeys {
			if key == nil || key.Name == nil || key.Expr != nil || (key.Dir != "" && key.Dir != ast.DirectionAsc && key.Dir != ast.DirectionDesc) {
				return Statement{}, errTableStatement
			}
			out.PrimaryKey = append(out.PrimaryKey, KeyPart{Name: strings.Clone(key.Name.Name), Descending: key.Dir == ast.DirectionDesc})
		}
	case *ast.DropTable:
		if node.IfExists {
			return Statement{}, errTableStatement
		}
		name, ok := localTableName(node.Name)
		if !ok {
			return Statement{}, errTableStatement
		}
		out.Table = name
	default:
		return Statement{}, errTableStatement
	}
	if !out.valid() {
		return Statement{}, errTableStatement
	}
	return out, nil
}

func admitLexical(input string) bool {
	lex := memefish.Lexer{File: &token.File{Buffer: input}}
	count, depth := 0, 0
	for {
		if lex.NextToken() != nil {
			return false
		}
		for _, comment := range lex.Token.Comments {
			if strings.HasPrefix(comment.Raw, "--") {
				fields := strings.Fields(strings.TrimSpace(strings.TrimPrefix(comment.Raw, "--")))
				if len(fields) > 0 && (strings.EqualFold(fields[0], "+migrate") || strings.EqualFold(fields[0], "+goose")) {
					return false
				}
			}
		}
		switch lex.Token.Kind {
		case token.TokenEOF:
			return depth == 0
		case "(", "[", "{", "<":
			depth++
			if depth > 64 {
				return false
			}
		case ")", "]", "}", ">":
			depth--
			if depth < 0 {
				return false
			}
		}
		count++
		if count > 16384 {
			return false
		}
	}
}

func localTableName(path *ast.Path) (string, bool) {
	if path == nil || len(path.Idents) != 1 || path.Idents[0] == nil {
		return "", false
	}
	name := path.Idents[0].Name
	return strings.Clone(name), validName(name) && !protectedTable(name)
}

func columnType(schema ast.SchemaType) (string, int64, bool) {
	switch typ := schema.(type) {
	case *ast.ScalarSchemaType:
		name := string(typ.Name)
		return name, 0, scalarType(name)
	case *ast.SizedSchemaType:
		name := string(typ.Name)
		if name != "STRING" && name != "BYTES" {
			return "", 0, false
		}
		if typ.Max {
			return name, -1, typ.Size == nil
		}
		value, ok := typ.Size.(*ast.IntLiteral)
		if !ok || value.Base != 10 {
			return "", 0, false
		}
		n, err := strconv.ParseInt(value.Value, 10, 64)
		return name, n, err == nil && validLength(name, n)
	default:
		return "", 0, false
	}
}

func scalarType(name string) bool {
	switch name {
	case "BOOL", "INT64", "FLOAT32", "FLOAT64", "NUMERIC", "DATE", "TIMESTAMP", "JSON":
		return true
	default:
		return false
	}
}

func validLength(typ string, n int64) bool {
	limit := int64(2621440)
	if typ == "BYTES" {
		limit = 10485760
	}
	return n == -1 || n >= 1 && n <= limit
}

func validName(name string) bool {
	if len(name) == 0 || len(name) > 128 || !asciiLetter(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !asciiLetter(c) && c != '_' && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func asciiLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func protectedTable(name string) bool {
	lower := strings.ToLower(name)
	return lower == "gomigrate" || lower == "gomigratecontrol" || strings.HasPrefix(lower, "gomigrate_") || strings.HasPrefix(lower, "spanner_") || lower == "information_schema"
}

func (s Statement) valid() bool {
	if !validName(s.Table) || protectedTable(s.Table) {
		return false
	}
	if !s.isCreate {
		return len(s.Columns) == 0 && len(s.PrimaryKey) == 0
	}
	if len(s.Columns) == 0 || len(s.Columns) > maxTableColumns || len(s.PrimaryKey) == 0 || len(s.PrimaryKey) > maxPrimaryKeyColumns {
		return false
	}
	columns := make(map[string]Column, len(s.Columns))
	for _, c := range s.Columns {
		lower := strings.ToLower(c.Name)
		if !validName(c.Name) {
			return false
		}
		if _, duplicate := columns[lower]; duplicate {
			return false
		}
		if c.Type == "STRING" || c.Type == "BYTES" {
			if !validLength(c.Type, c.Length) {
				return false
			}
		} else if !scalarType(c.Type) || c.Length != 0 {
			return false
		}
		columns[lower] = c
	}
	seen := make(map[string]bool, len(s.PrimaryKey))
	for _, key := range s.PrimaryKey {
		lower := strings.ToLower(key.Name)
		c, ok := columns[lower]
		if !ok || c.Name != key.Name || seen[lower] || c.Type == "FLOAT32" || c.Type == "JSON" {
			return false
		}
		seen[lower] = true
	}
	return true
}

// SQL validates caller-visible fields and returns canonical GoogleSQL. Nullable
// primary keys remain nullable; ASC/DESC are always explicit. No terminator is added.
func (s Statement) SQL() (string, error) {
	if !s.valid() {
		return "", errTableStatement
	}
	return s.canonicalSQL(), nil
}

func (s Statement) canonicalSQL() string {
	return s.render("")
}

func (s Statement) render(marker string) string {
	var b strings.Builder
	if !s.isCreate {
		return "DROP TABLE `" + s.Table + "`"
	}
	b.WriteString("CREATE TABLE `")
	b.WriteString(s.Table)
	b.WriteString("` (")
	for i, c := range s.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('`')
		b.WriteString(c.Name)
		b.WriteString("` ")
		b.WriteString(c.Type)
		if c.Length != 0 {
			b.WriteByte('(')
			if c.Length == -1 {
				b.WriteString("MAX")
			} else {
				b.WriteString(strconv.FormatInt(c.Length, 10))
			}
			b.WriteByte(')')
		}
		if c.NotNull {
			b.WriteString(" NOT NULL")
		}
	}
	if marker != "" {
		key := s.PrimaryKey[0].Name
		b.WriteString(", CONSTRAINT `")
		b.WriteString(marker)
		b.WriteString("` CHECK (`")
		b.WriteString(key)
		b.WriteString("` IS NULL OR `")
		b.WriteString(key)
		b.WriteString("` IS NOT NULL)")
	}
	b.WriteString(") PRIMARY KEY (")
	for i, key := range s.PrimaryKey {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('`')
		b.WriteString(key.Name)
		b.WriteByte('`')
		if key.Descending {
			b.WriteString(" DESC")
		} else {
			b.WriteString(" ASC")
		}
	}
	b.WriteByte(')')
	return b.String()
}
