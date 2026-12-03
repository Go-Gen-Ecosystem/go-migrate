// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package tableddl compiles a bounded scalar CREATE/DROP TABLE grammar.
package tableddl

import (
	"strings"
	"unicode/utf8"

	"github.com/go-gen-ecosystem/go-migrate/internal/script"
)

// Column is the common scalar column representation.
type Column struct {
	Name, Type string
	NotNull    bool
}

// ColumnLike preserves each adapter's public column type and slice identity.
type ColumnLike interface {
	~struct {
		Name, Type string
		NotNull    bool
	}
}

// Profile supplies dialect-specific names, types and comment semantics.
type Profile struct {
	Fold                                  func(string) string
	Identifier, Protected, Reserved, Type func(string) bool
	NestedComments                        bool
	// SlashLineComments admits QL's additional // line comment syntax.
	SlashLineComments bool
	// ImplicitRowID selects tables whose engine supplies the record key.
	// Their declarations must omit an explicit PRIMARY KEY.
	ImplicitRowID bool
	MaxBytes      int
	// FoldQuotedIdentifiers applies Fold to double-quoted names as well as
	// unquoted names. SQLite opts in because quoting does not change its
	// identifier case comparison; the default preserves quoted names exactly.
	FoldQuotedIdentifiers bool
}

// Definition is a validated local statement; adapters retain their public types.
type Definition[C ColumnLike] struct {
	Table      string
	Columns    []C
	PrimaryKey string
	Create     bool
}

// MaxColumns bounds declaration and validation work.
const MaxColumns = 256

// Parse rejects unsupported syntax without retaining the authored input.
func Parse[C ColumnLike](input string, profile Profile) (Definition[C], bool) {
	if len(input) > profile.MaxBytes || !utf8.ValidString(input) || strings.IndexByte(input, 0) >= 0 {
		return Definition[C]{}, false
	}
	p := parser[C]{remaining: input, profile: profile}
	p.advance()
	var out Definition[C]
	switch {
	case p.take("CREATE"):
		out.Create = true
		if !p.take("TABLE") {
			return Definition[C]{}, false
		}
		name, ok := p.identifier()
		if !ok || !p.take("(") {
			return Definition[C]{}, false
		}
		out.Table = name
		if !p.columns(&out) {
			return Definition[C]{}, false
		}
	case p.take("DROP"):
		if !p.take("TABLE") {
			return Definition[C]{}, false
		}
		name, ok := p.identifier()
		if !ok {
			return Definition[C]{}, false
		}
		out.Table = name
	default:
		return Definition[C]{}, false
	}
	p.take(";")
	if p.bad || p.current != "" || !out.Valid(profile) {
		return Definition[C]{}, false
	}
	return out, true
}

type parser[C ColumnLike] struct {
	profile            Profile
	remaining, current string
	bad                bool
}

func (p *parser[C]) advance() {
	p.current = ""
	for !p.bad {
		p.remaining = strings.TrimLeft(p.remaining, " \t\r\n\f\v")
		switch {
		case strings.HasPrefix(p.remaining, "--") || p.profile.SlashLineComments && strings.HasPrefix(p.remaining, "//"):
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
				case p.profile.NestedComments && strings.HasPrefix(p.remaining[i:], "/*"):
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

func (p *parser[C]) take(token string) bool {
	if p.bad || !strings.EqualFold(p.current, token) {
		return false
	}
	p.advance()
	return true
}

func (p *parser[C]) identifier() (string, bool) {
	name := p.current
	quoted := len(name) >= 2 && name[0] == '"' && name[len(name)-1] == '"'
	if quoted {
		name = name[1 : len(name)-1]
		if p.profile.FoldQuotedIdentifiers {
			name = p.profile.Fold(name)
		}
	} else {
		if p.profile.Reserved(name) {
			return "", false
		}
		name = p.profile.Fold(name)
	}
	if p.bad || !p.profile.Identifier(name) || p.profile.Protected(name) {
		return "", false
	}
	p.advance()
	return strings.Clone(name), true
}

func (p *parser[C]) columns(out *Definition[C]) bool {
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
		if !ok || len(out.Columns) >= MaxColumns {
			return false
		}
		typeName := strings.Clone(strings.ToUpper(p.current))
		if !p.profile.Type(typeName) {
			return false
		}
		p.advance()
		column := Column{Name: name, Type: typeName}
		if !p.qualifiers(&column, &out.PrimaryKey) {
			return false
		}
		out.Columns = append(out.Columns, C(column))
		if p.take(")") {
			break
		}
		if !p.take(",") {
			return false
		}
	}
	for i, raw := range out.Columns {
		column := Column(raw)
		if column.Name == out.PrimaryKey {
			column.NotNull = true
			out.Columns[i] = C(column)
		}
	}
	return true
}

func (p *parser[C]) qualifiers(column *Column, primary *string) bool {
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

// Valid checks structure, including caller-mutated statements.
func (s Definition[C]) Valid(profile Profile) bool {
	if !profile.Identifier(s.Table) || profile.Protected(s.Table) {
		return false
	}
	if !s.Create {
		return len(s.Columns) == 0 && s.PrimaryKey == ""
	}
	if len(s.Columns) == 0 || len(s.Columns) > MaxColumns || (s.PrimaryKey == "") != profile.ImplicitRowID {
		return false
	}
	primary := profile.ImplicitRowID
	seen := make(map[string]bool, len(s.Columns))
	for _, raw := range s.Columns {
		column := Column(raw)
		if !profile.Identifier(column.Name) || profile.Protected(column.Name) || !profile.Type(column.Type) || seen[column.Name] {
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

// Render reconstructs already validated SQL with a trusted quoted prefix.
func (s Definition[C]) Render(prefix string) string {
	return s.RenderWithTypes(prefix, nil)
}

// RenderWithTypes reconstructs validated SQL with a trusted quoted prefix and
// an optional dialect-specific renderer for each already validated type name.
// A nil renderer preserves the canonical column type spelling.
func (s Definition[C]) RenderWithTypes(prefix string, renderType func(string) string) string {
	return s.RenderWithConstraint(prefix, renderType, "")
}

// RenderWithConstraint gives the primary key an explicit constraint name.
// An empty name leaves naming to the database.
func (s Definition[C]) RenderWithConstraint(prefix string, renderType func(string) string, primaryConstraint string) string {
	return s.render(prefix, renderType, primaryConstraint, `"`)
}

// RenderUnquoted emits a validated definition for dialects that use bare
// identifiers. Its caller must admit only identifiers safe in that dialect.
func (s Definition[C]) RenderUnquoted() string { return s.render("", nil, "", "") }

func (s Definition[C]) render(prefix string, renderType func(string) string, primaryConstraint, quote string) string {
	name := prefix + quote + s.Table + quote
	if !s.Create {
		return "DROP TABLE " + name
	}
	var b strings.Builder
	b.WriteString("CREATE TABLE ")
	b.WriteString(name)
	b.WriteString(" (")
	for i, raw := range s.Columns {
		column := Column(raw)
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(quote)
		b.WriteString(column.Name)
		b.WriteString(quote)
		b.WriteByte(' ')
		if renderType == nil {
			b.WriteString(column.Type)
		} else {
			b.WriteString(renderType(column.Type))
		}
		if column.NotNull {
			b.WriteString(" NOT NULL")
		}
	}
	if s.PrimaryKey == "" {
		b.WriteByte(')')
		return b.String()
	}
	b.WriteString(", ")
	if primaryConstraint != "" {
		b.WriteString(`CONSTRAINT "`)
		b.WriteString(strings.ReplaceAll(primaryConstraint, `"`, `""`))
		b.WriteString(`" `)
	}
	b.WriteString("PRIMARY KEY (")
	b.WriteString(quote)
	b.WriteString(s.PrimaryKey)
	b.WriteString(quote)
	b.WriteString("))")
	return b.String()
}
