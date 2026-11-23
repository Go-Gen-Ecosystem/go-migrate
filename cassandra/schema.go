// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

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

const maxColumns = 256
const maxKeyColumns = 32

type tableParser struct {
	scan    scanner
	current cqlToken
}

func compileStatement(data []byte) (Statement, error) {
	if len(data) > nativecatalog.MaxFileBytes || !utf8.Valid(data) {
		return Statement{}, unsupportedSchema()
	}
	p := tableParser{scan: scanner{input: strings.TrimPrefix(string(data), "\ufeff")}}
	p.advance()
	var out Statement
	switch {
	case p.word("CREATE"):
		if !p.word("TABLE") {
			return Statement{}, unsupportedSchema()
		}
		var ok bool
		out.Name, ok = p.identifier(48)
		if !ok || protectedName(out.Name) || !p.punctuation("(") {
			return Statement{}, unsupportedSchema()
		}
		out.Kind = CreateTable
		if !p.columns(&out) || !validateKeys(out) {
			return Statement{}, unsupportedSchema()
		}
		out.CQL = renderCreate(out)
	case p.word("DROP"):
		if !p.word("TABLE") {
			return Statement{}, unsupportedSchema()
		}
		var ok bool
		out.Name, ok = p.identifier(48)
		if !ok || protectedName(out.Name) {
			return Statement{}, unsupportedSchema()
		}
		out.Kind = DropTable
		out.CQL = "DROP TABLE " + quote(out.Name)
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
	if token.punctuation || token.text == "" || len(token.text) > limit || !token.quoted && reserved(token.text) {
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
		if !ok || len(out.Columns) >= maxColumns {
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
		if !ok || len(out.PartitionKey)+len(out.ClusteringKey) >= maxKeyColumns {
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
		if !ok || len(keys) >= maxKeyColumns {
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

func validateKeys(out Statement) bool {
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
	typeName := strings.ToLower(token.text)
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
		parts = append(parts, quote(column.Name)+" "+column.Type)
	}
	partition := quotedNames(out.PartitionKey)
	if len(out.PartitionKey) > 1 {
		partition = "(" + partition + ")"
	}
	if len(out.ClusteringKey) > 0 {
		partition += ", " + quotedNames(out.ClusteringKey)
	}
	parts = append(parts, "PRIMARY KEY ("+partition+")")
	return "CREATE TABLE " + quote(out.Name) + " (" + strings.Join(parts, ", ") + ")"
}

func quotedNames(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = quote(name)
	}
	return strings.Join(quoted, ", ")
}
func quote(name string) string { return `"` + name + `"` }
func protectedName(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), "gomigrate_") || strings.EqualFold(name, "GoMigrateControl")
}

// Apache Cassandra 5.0: pylib/cqlshlib/cqlhandling.py cql_keywords_reserved,
// matching src/antlr/Parser.g's unreserved-keyword alternatives. Boolean
// literals also cannot be unquoted identifiers. Quoted keywords remain valid.
// https://github.com/apache/cassandra/blob/cassandra-5.0/pylib/cqlshlib/cqlhandling.py
func reserved(word string) bool {
	switch strings.ToUpper(word) {
	case "ADD", "ALLOW", "ALTER", "AND", "APPLY", "ASC", "AUTHORIZE", "BATCH", "BEGIN", "BY", "COLUMNFAMILY", "CREATE", "DELETE", "DESC", "DESCRIBE", "DROP", "ENTRIES", "EXECUTE", "FALSE", "FROM", "FULL", "GRANT", "IF", "IN", "INDEX", "INFINITY", "INSERT", "INTO", "IS", "KEYSPACE", "LIMIT", "MATERIALIZED", "MODIFY", "NAN", "NORECURSIVE", "NOT", "NULL", "OF", "ON", "OR", "ORDER", "PRIMARY", "RENAME", "REVOKE", "SCHEMA", "SELECT", "SET", "TABLE", "TO", "TOKEN", "TRUE", "TRUNCATE", "UNLOGGED", "UPDATE", "USE", "USING", "VIEW", "WHERE", "WITH":
		return true
	default:
		return false
	}
}

func unsupportedSchema() error {
	return fmt.Errorf("expected one unqualified native scalar CREATE TABLE with a valid primary key, or DROP TABLE, without options or conditionals: %w", migrate.ErrInvalidArgument)
}
