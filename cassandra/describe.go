// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqldescribe"
)

var errRuntimeTableAbsent = errors.New("runtime table is absent")

func tableDescribeQuery(keyspace, name string) string {
	return "DESCRIBE TABLE " + quote(keyspace) + "." + quote(name) + " WITH INTERNALS"
}

// Only this precise native error from our bounded, qualified DESCRIBE proves
// runtime absence. Syntax, permission, missing-keyspace and transport errors do
// not. Never retain or return the server's text.
func missingDescribedTable(query string, err error) bool {
	tokens, ok := cqldescribe.Tokenize(query)
	if !ok || len(tokens) != 7 || tokens[0].Text != "DESCRIBE" || tokens[1].Text != "TABLE" || tokens[3].Text != "." || tokens[5].Text != "WITH" || tokens[6].Text != "INTERNALS" {
		return false
	}
	return missingTableError(err, tokens[2].Text, tokens[4].Text)
}

func missingTableError(err error, keyspace, name string) bool {
	var request gocql.RequestError
	return errors.As(err, &request) && request.Code() == gocql.ErrCodeInvalid && request.Message() == fmt.Sprintf("Table '%s' not found in keyspace '%s'", name, keyspace)
}

func verifyRuntimeTable(ctx context.Context, reader metadataReader, host, keyspace string, table tableEvidence) error {
	rows, err := reader.rows(ctx, host, tableDescribeQuery(keyspace, table.Name))
	if errors.Is(err, errRuntimeTableAbsent) {
		if table.ID == "" {
			return nil
		}
		return ErrEvidence
	}
	if err != nil {
		return metadataFailure(ctx, ErrEvidence, err)
	}
	text, ok := descriptorRow(rows, keyspace, "table", table.Name)
	if !ok || table.ID == "" || !runtimeTableMatches(text, keyspace, table) {
		return ErrEvidence
	}
	return nil
}

func descriptorRow(rows []map[string]any, keyspace, kind, name string) (string, bool) {
	if len(rows) != 1 {
		return "", false
	}
	row := rows[0]
	text, ok := row["create_statement"].(string)
	return text, ok && len(text) <= cqldescribe.MaxBytes && descriptorName(row["keyspace_name"], keyspace) && row["type"] == kind && descriptorName(row["name"], name)
}

func descriptorName(raw any, want string) bool {
	value, ok := raw.(string)
	return ok && (value == want || value == quote(want))
}

func runtimeKeyspaceMatches(text, name string, replication map[string]string) bool {
	tokens, ok := cqldescribe.Tokenize(text)
	if !ok {
		return false
	}
	p := cqldescribe.Parser{Tokens: tokens}
	if !p.Take("CREATE") || !p.Take("KEYSPACE") || !p.Identifier(name) || !p.Take("WITH") {
		return false
	}
	seen := map[string]bool{}
	for {
		if p.Pos >= len(tokens) {
			return false
		}
		key := strings.ToLower(tokens[p.Pos].Text)
		if tokens[p.Pos].Kind != 'w' || seen[key] {
			return false
		}
		seen[key] = true
		p.Pos++
		if !p.Take("=") {
			return false
		}
		switch key {
		case "replication":
			if !p.Take("{") {
				return false
			}
			values := map[string]string{}
			for {
				if p.Pos >= len(tokens) || tokens[p.Pos].Kind != 's' {
					return false
				}
				key := tokens[p.Pos].Text
				p.Pos++
				if _, exists := values[key]; exists || !p.Take(":") || p.Pos >= len(tokens) || tokens[p.Pos].Kind != 's' {
					return false
				}
				values[key] = tokens[p.Pos].Text
				p.Pos++
				if p.Take("}") {
					break
				}
				if !p.Take(",") {
					return false
				}
			}
			if values["class"] == "NetworkTopologyStrategy" {
				values["class"] = "org.apache.cassandra.locator.NetworkTopologyStrategy"
			}
			if !reflect.DeepEqual(values, replication) {
				return false
			}
		case "durable_writes":
			if !p.Take("true") {
				return false
			}
		default:
			return false
		}
		if !p.Take("AND") {
			break
		}
	}
	return seen["replication"] && seen["durable_writes"] && p.Done()
}

func runtimeTableMatches(text, keyspace string, table tableEvidence) bool {
	body, p, ok := cqldescribe.TableBody(text, keyspace, table.Name)
	if !ok {
		return false
	}
	tokens := p.Tokens
	// Reuse the production closed table grammar for columns and ordered keys.
	// The protected journal uses the same grammar with a temporary safe name.
	compiled, err := compileStatement([]byte("CREATE TABLE \"runtime_table\" " + body))
	if err != nil {
		return false
	}
	compiled.Name = table.Name
	if !table.matches(compiled) || !p.Take("WITH") {
		return false
	}
	seen := map[string]bool{}
	for {
		if p.Pos >= len(tokens) || tokens[p.Pos].Kind != 'w' {
			return false
		}
		key := strings.ToLower(tokens[p.Pos].Text)
		p.Pos++
		if seen[key] {
			return false
		}
		seen[key] = true
		if key == "clustering" {
			if !p.Take("ORDER") || !p.Take("BY") || !p.Take("(") {
				return false
			}
			for i, name := range compiled.ClusteringKey {
				if i > 0 && !p.Take(",") {
					return false
				}
				if !p.Identifier(name) || !p.Take("ASC") {
					return false
				}
			}
			if len(compiled.ClusteringKey) == 0 || !p.Take(")") {
				return false
			}
		} else {
			if !p.Take("=") {
				return false
			}
			start := p.Pos
			if !p.OptionValue() {
				return false
			}
			value := tokens[start:p.Pos]
			switch key {
			case "id":
				if !cqldescribe.SingleToken(value, 'w', table.ID) {
					return false
				}
			case "default_time_to_live":
				if !cqldescribe.SingleToken(value, 'w', "0") {
					return false
				}
			case "gc_grace_seconds":
				if !cqldescribe.SingleToken(value, 'w', "864000") {
					return false
				}
			case "cdc":
				if !cqldescribe.SingleToken(value, 'w', "false") {
					return false
				}
			case "comment":
				if !cqldescribe.SingleToken(value, 's', "") {
					return false
				}
			case "extensions":
				if len(value) != 2 || !cqldescribe.SingleToken(value[:1], 'p', "{") || !cqldescribe.SingleToken(value[1:], 'p', "}") {
					return false
				}
			}
		}
		if !p.Take("AND") {
			break
		}
	}
	return seen["id"] && seen["default_time_to_live"] && seen["gc_grace_seconds"] && seen["cdc"] && seen["comment"] && seen["extensions"] && (len(compiled.ClusteringKey) == 0 || seen["clustering"]) && p.Done()
}

func keyspaceDescribeQuery(keyspace string) string {
	return "DESCRIBE ONLY KEYSPACE " + quote(keyspace)
}

func verifyRuntimeKeyspace(ctx context.Context, reader metadataReader, host, keyspace string, replication map[string]string) error {
	rows, err := reader.rows(ctx, host, keyspaceDescribeQuery(keyspace))
	if err != nil {
		return metadataFailure(ctx, ErrTopology, err)
	}
	text, ok := descriptorRow(rows, keyspace, "keyspace", keyspace)
	if !ok || !runtimeKeyspaceMatches(text, keyspace, replication) {
		return ErrTopology
	}
	return nil
}
