// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"strings"

	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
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

const maxColumns = cqlschema.MaxColumns
const maxKeyColumns = cqlschema.MaxKeyColumns

func compileStatement(data []byte) (Statement, error) {
	parsed, err := cqlschema.Compile(data, reserved)
	if err != nil {
		return Statement{}, err
	}
	return fromCompiled(parsed), nil
}

func fromCompiled(parsed cqlschema.Statement) Statement {
	columns := make([]Column, len(parsed.Columns))
	for i, column := range parsed.Columns {
		columns[i] = Column(column)
	}
	if parsed.Columns == nil {
		columns = nil
	}
	return Statement{Kind: Kind(parsed.Kind), Name: parsed.Name, Columns: columns, PartitionKey: parsed.PartitionKey, ClusteringKey: parsed.ClusteringKey, CQL: parsed.CQL}
}

func toCompiled(st Statement) cqlschema.Statement {
	columns := make([]cqlschema.Column, len(st.Columns))
	for i, column := range st.Columns {
		columns[i] = cqlschema.Column(column)
	}
	if st.Columns == nil {
		columns = nil
	}
	return cqlschema.Statement{Kind: cqlschema.Kind(st.Kind), Name: st.Name, Columns: columns, PartitionKey: st.PartitionKey, ClusteringKey: st.ClusteringKey, CQL: st.CQL}
}
func validateKeys(out Statement) bool {
	columns := make([]cqlschema.Column, len(out.Columns))
	for i, column := range out.Columns {
		columns[i] = cqlschema.Column(column)
	}
	return cqlschema.ValidateKeys(cqlschema.Statement{Columns: columns, PartitionKey: out.PartitionKey, ClusteringKey: out.ClusteringKey})
}
func quote(name string) string       { return cqlschema.Quote(name) }
func protectedName(name string) bool { return cqlschema.ProtectedName(name) }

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
