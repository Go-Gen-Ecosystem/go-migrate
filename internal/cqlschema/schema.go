// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package cqlschema compiles the shared bounded scalar-table CQL grammar.
package cqlschema

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
)

// Kind identifies one supported native table operation.
type Kind string

const (
	// CreateTable declares scalar columns and an ordered primary key.
	CreateTable Kind = "create_table"
	// DropTable removes one unqualified application table.
	DropTable Kind = "drop_table"
)

// Column retains an actual identifier and a canonical native scalar type.
type Column struct{ Name, Type string }

// Statement is a typed command and its exact canonical CQL. Columns retain
// declaration order. PartitionKey and ClusteringKey retain their distinct order;
// inline keys become the same canonical table-level primary-key declaration.
type Statement struct {
	Kind                        Kind
	Name                        string
	Columns                     []Column
	PartitionKey, ClusteringKey []string
	CQL                         string
}

// MaxColumns bounds the admitted scalar declaration count.
const MaxColumns = 256

// MaxKeyColumns bounds the total partition and clustering components.
const MaxKeyColumns = 32

type tableParser struct {
	scan     scanner
	current  cqlToken
	reserved func(string) bool
}

// Compile reconstructs one safe local CQL statement under the product keyword profile.
func Compile(data []byte, reserved func(string) bool) (Statement, error) {
	if reserved == nil || len(data) > nativecatalog.MaxFileBytes || !utf8.Valid(data) {
		return Statement{}, unsupportedSchema()
	}
	p := tableParser{scan: scanner{input: strings.TrimPrefix(string(data), "\ufeff")}, reserved: reserved}
	p.advance()
	var out Statement
	switch {
	case p.word("CREATE"):
		if !p.word("TABLE") {
			return Statement{}, unsupportedSchema()
		}
		var ok bool
		out.Name, ok = p.identifier(48)
		if !ok || ProtectedName(out.Name) || !p.punctuation("(") {
			return Statement{}, unsupportedSchema()
		}
		out.Kind = CreateTable
		if !p.columns(&out) || !ValidateKeys(out) {
			return Statement{}, unsupportedSchema()
		}
		out.CQL = renderCreate(out)
	case p.word("DROP"):
		if !p.word("TABLE") {
			return Statement{}, unsupportedSchema()
		}
		var ok bool
		out.Name, ok = p.identifier(48)
		if !ok || ProtectedName(out.Name) {
			return Statement{}, unsupportedSchema()
		}
		out.Kind = DropTable
		out.CQL = "DROP TABLE " + Quote(out.Name)
	default:
		return Statement{}, unsupportedSchema()
	}
	p.punctuation(";")
	if p.scan.bad || p.current.text != "" {
		return Statement{}, unsupportedSchema()
	}
	return out, nil
}

func (p *tableParser) advance() { p.current = p.scan.next() }
func (p *tableParser) word(word string) bool {
	if p.current.quoted || p.current.punctuation || !strings.EqualFold(p.current.text, word) {
		return false
	}
	p.advance()
	return true
}
func (p *tableParser) punctuation(mark string) bool {
	if !p.current.punctuation || p.current.text != mark {
		return false
	}
	p.advance()
	return true
}
func (p *tableParser) identifier(limit int) (string, bool) {
	token := p.current
	if token.punctuation || token.text == "" || len(token.text) > limit || !token.quoted && p.reserved(token.text) {
		return "", false
	}
	name := token.text
	if !token.quoted {
		name = strings.ToLower(name)
	}
	p.advance()
	return strings.Clone(name), true
}

func (p *tableParser) columns(out *Statement) bool {
	for {
		if p.word("PRIMARY") {
			if len(out.Columns) == 0 || len(out.PartitionKey) != 0 || !p.word("KEY") || !p.primaryKey(out) {
				return false
			}
			return p.punctuation(")")
		}
		name, ok := p.identifier(128)
		if !ok || len(out.Columns) >= MaxColumns {
			return false
		}
		for _, column := range out.Columns {
			if column.Name == name {
				return false
			}
		}
		typeName, ok := nativeType(p.current)
		if !ok {
			return false
		}
		p.advance()
		out.Columns = append(out.Columns, Column{name, typeName})
		if p.word("PRIMARY") {
			if len(out.PartitionKey) != 0 || !p.word("KEY") {
				return false
			}
			out.PartitionKey = []string{name}
		}
		if p.punctuation(")") {
			return true
		}
		if !p.punctuation(",") {
			return false
		}
	}
}

func (p *tableParser) primaryKey(out *Statement) bool {
	if !p.punctuation("(") {
		return false
	}
	if p.punctuation("(") {
		var ok bool
		out.PartitionKey, ok = p.keyList()
		if !ok {
			return false
		}
	} else {
		name, ok := p.identifier(128)
		if !ok {
			return false
		}
		out.PartitionKey = []string{name}
	}
	for p.punctuation(",") {
		name, ok := p.identifier(128)
		if !ok || len(out.PartitionKey)+len(out.ClusteringKey) >= MaxKeyColumns {
			return false
		}
		out.ClusteringKey = append(out.ClusteringKey, name)
	}
	return p.punctuation(")")
}

func (p *tableParser) keyList() ([]string, bool) {
	var keys []string
	for {
		name, ok := p.identifier(128)
		if !ok || len(keys) >= MaxKeyColumns {
			return nil, false
		}
		keys = append(keys, name)
		if p.punctuation(")") {
			return keys, true
		}
		if !p.punctuation(",") {
			return nil, false
		}
	}
}

// ValidateKeys checks ordered key membership and counter/duration restrictions.
func ValidateKeys(out Statement) bool {
	if len(out.PartitionKey) == 0 {
		return false
	}
	keys := append(slices.Clone(out.PartitionKey), out.ClusteringKey...)
	for i, key := range keys {
		if slices.Contains(keys[:i], key) {
			return false
		}
		found := false
		for _, column := range out.Columns {
			if column.Name == key {
				found = column.Type != "counter" && column.Type != "duration"
				break
			}
		}
		if !found {
			return false
		}
	}
	regular, counters := 0, 0
	for _, column := range out.Columns {
		if !slices.Contains(keys, column.Name) {
			regular++
			if column.Type == "counter" {
				counters++
			}
		}
	}
	return counters == 0 || counters == regular
}

func nativeType(token cqlToken) (string, bool) {
	if token.quoted || token.punctuation {
		return "", false
	}
	return NativeType(token.text)
}

// NativeType returns a canonical supported scalar type (varchar aliases text).
func NativeType(name string) (string, bool) {
	typeName := strings.ToLower(name)
	switch typeName {
	case "varchar":
		return "text", true
	case "ascii", "bigint", "blob", "boolean", "counter", "date", "decimal", "double", "duration", "float", "inet", "int", "smallint", "text", "time", "timestamp", "timeuuid", "tinyint", "uuid", "varint":
		return strings.Clone(typeName), true
	default:
		return "", false
	}
}

func renderCreate(out Statement) string {
	parts := make([]string, 0, len(out.Columns)+1)
	for _, column := range out.Columns {
		parts = append(parts, Quote(column.Name)+" "+column.Type)
	}
	partition := quotedNames(out.PartitionKey)
	if len(out.PartitionKey) > 1 {
		partition = "(" + partition + ")"
	}
	if len(out.ClusteringKey) > 0 {
		partition += ", " + quotedNames(out.ClusteringKey)
	}
	parts = append(parts, "PRIMARY KEY ("+partition+")")
	return "CREATE TABLE " + Quote(out.Name) + " (" + strings.Join(parts, ", ") + ")"
}

func quotedNames(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = Quote(name)
	}
	return strings.Join(quoted, ", ")
}

// Quote renders an already validated CQL identifier.
func Quote(name string) string { return `"` + name + `"` }

// ProtectedName reserves the common migration-control object namespace.
func ProtectedName(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), "gomigrate_") || strings.EqualFold(name, "GoMigrateControl")
}

func unsupportedSchema() error {
	return fmt.Errorf("expected one unqualified native scalar CREATE TABLE with a valid primary key, or DROP TABLE, without options or conditionals: %w", migrate.ErrInvalidArgument)
}
