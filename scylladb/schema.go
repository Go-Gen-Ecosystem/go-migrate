// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package scylladb

import (
	"strings"

	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
)

// Kind identifies one supported native table operation.
type Kind = cqlschema.Kind

const (
	// CreateTable declares scalar columns and an ordered primary key.
	CreateTable = cqlschema.CreateTable
	// DropTable removes one unqualified application table.
	DropTable = cqlschema.DropTable
)

// Column retains an actual identifier and a canonical native scalar type.
type Column = cqlschema.Column

// Statement retains canonical CQL and ordered columns and primary-key components.
type Statement = cqlschema.Statement

// ScyllaDB 6.2 Cql.g keyword tokens minus its unreserved_keyword alternatives.
// DESC, DESCRIBE and EXECUTE are unreserved here, unlike Apache Cassandra 5.
// Quoted keywords remain valid identifiers in the admitted ASCII subset.
// https://github.com/scylladb/scylladb/blob/bff9ddde1283907e3909f96e31d1e79ccc61957c/cql3/Cql.g
func reserved(word string) bool {
	switch strings.ToUpper(word) {
	case "CAST", "DEFAULT", "REPLACE", "UNSET", "SCYLLA_TIMEUUID_LIST_INDEX", "SCYLLA_COUNTER_SHARD_LIST", "SCYLLA_CLUSTERING_BOUND", "ADD", "ALLOW", "ALTER", "AND", "APPLY", "ASC", "AUTHORIZE", "BATCH", "BEGIN", "BY", "COLUMNFAMILY", "CREATE", "DELETE", "DROP", "ENTRIES", "FALSE", "FROM", "FULL", "GRANT", "IF", "IN", "INDEX", "INFINITY", "INSERT", "INTO", "IS", "KEYSPACE", "LIMIT", "MATERIALIZED", "MODIFY", "NAN", "NORECURSIVE", "NOT", "NULL", "OF", "ON", "OR", "ORDER", "PRIMARY", "RENAME", "REVOKE", "SCHEMA", "SELECT", "SET", "TABLE", "TO", "TOKEN", "TRUE", "TRUNCATE", "UNLOGGED", "UPDATE", "USE", "USING", "VIEW", "WHERE", "WITH":
		return true
	default:
		return false
	}
}
