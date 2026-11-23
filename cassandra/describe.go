// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"unicode/utf8"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
)

var errRuntimeTableAbsent = errors.New("runtime table is absent")

func tableDescribeQuery(keyspace, name string) string {
	return "DESCRIBE TABLE " + quote(keyspace) + "." + quote(name) + " WITH INTERNALS"
}

// Only this precise native error from our bounded, qualified DESCRIBE proves
// runtime absence. Syntax, permission, missing-keyspace and transport errors do
// not. Never retain or return the server's text.
func missingDescribedTable(query string, err error) bool {
	tokens, ok := descriptorTokens(query)
	if !ok || len(tokens) != 7 || tokens[0].text != "DESCRIBE" || tokens[1].text != "TABLE" || tokens[3].text != "." || tokens[5].text != "WITH" || tokens[6].text != "INTERNALS" {
		return false
	}
	return missingTableError(err, tokens[2].text, tokens[4].text)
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

const maxDescriptorBytes = 128 << 10

// DESCRIBE reads the coordinator's live schema objects, unlike system_schema.
// Parse its bounded structure, keeping quoted literals opaque: text inside a
// comment or an option value must never masquerade as UUID/column evidence.
type descriptorToken struct {
	text       string
	kind       byte // w: word/number, i: quoted identifier, s: string, p: punctuation
	start, end int
}

func descriptorTokens(text string) ([]descriptorToken, bool) {
	if len(text) == 0 || len(text) > maxDescriptorBytes || !utf8.ValidString(text) {
		return nil, false
	}
	var tokens []descriptorToken
	for i := 0; i < len(text); {
		if strings.ContainsRune(" \r\n\t\f", rune(text[i])) {
			i++
			continue
		}
		start := i
		switch {
		case text[i] == '\'' || text[i] == '"':
			mark := text[i]
			i++
			var value strings.Builder
			closed := false
			for i < len(text) {
				if text[i] == mark {
					i++
					if i < len(text) && text[i] == mark {
						value.WriteByte(mark)
						i++
						continue
					}
					closed = true
					break
				}
				value.WriteByte(text[i])
				i++
			}
			if !closed {
				return nil, false
			}
			kind := byte('s')
			if mark == '"' {
				kind = 'i'
			}
			tokens = append(tokens, descriptorToken{value.String(), kind, start, i})
		case strings.ContainsRune("().,;={}:[]", rune(text[i])):
			i++
			tokens = append(tokens, descriptorToken{text[start:i], 'p', start, i})
		default:
			for i < len(text) && (cqlschema.NameByte(text[i]) || text[i] == '-') {
				i++
			}
			if i == start {
				return nil, false
			}
			tokens = append(tokens, descriptorToken{text[start:i], 'w', start, i})
		}
		if len(tokens) > 16384 {
			return nil, false
		}
	}
	return tokens, true
}

func descriptorRow(rows []map[string]any, keyspace, kind, name string) (string, bool) {
	if len(rows) != 1 {
		return "", false
	}
	row := rows[0]
	text, ok := row["create_statement"].(string)
	return text, ok && len(text) <= maxDescriptorBytes && descriptorName(row["keyspace_name"], keyspace) && row["type"] == kind && descriptorName(row["name"], name)
}

func descriptorName(raw any, want string) bool {
	value, ok := raw.(string)
	return ok && (value == want || value == quote(want))
}

type descriptorParser struct {
	tokens []descriptorToken
	pos    int
}

func (p *descriptorParser) take(text string) bool {
	if p.pos >= len(p.tokens) || p.tokens[p.pos].kind == 's' || p.tokens[p.pos].kind == 'i' || !strings.EqualFold(p.tokens[p.pos].text, text) {
		return false
	}
	p.pos++
	return true
}
func (p *descriptorParser) identifier(want string) bool {
	if p.pos >= len(p.tokens) {
		return false
	}
	token := p.tokens[p.pos]
	if token.kind != 'i' && token.kind != 'w' || token.kind == 'w' && strings.ToLower(token.text) != want || token.kind == 'i' && token.text != want {
		return false
	}
	p.pos++
	return true
}
func (p *descriptorParser) done() bool { p.take(";"); return p.pos == len(p.tokens) }

func runtimeKeyspaceMatches(text, name string, replication map[string]string) bool {
	tokens, ok := descriptorTokens(text)
	if !ok {
		return false
	}
	p := descriptorParser{tokens: tokens}
	if !p.take("CREATE") || !p.take("KEYSPACE") || !p.identifier(name) || !p.take("WITH") {
		return false
	}
	seen := map[string]bool{}
	for {
		if p.pos >= len(tokens) {
			return false
		}
		key := strings.ToLower(tokens[p.pos].text)
		if tokens[p.pos].kind != 'w' || seen[key] {
			return false
		}
		seen[key] = true
		p.pos++
		if !p.take("=") {
			return false
		}
		switch key {
		case "replication":
			if !p.take("{") {
				return false
			}
			values := map[string]string{}
			for {
				if p.pos >= len(tokens) || tokens[p.pos].kind != 's' {
					return false
				}
				key := tokens[p.pos].text
				p.pos++
				if _, exists := values[key]; exists || !p.take(":") || p.pos >= len(tokens) || tokens[p.pos].kind != 's' {
					return false
				}
				values[key] = tokens[p.pos].text
				p.pos++
				if p.take("}") {
					break
				}
				if !p.take(",") {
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
			if !p.take("true") {
				return false
			}
		default:
			return false
		}
		if !p.take("AND") {
			break
		}
	}
	return seen["replication"] && seen["durable_writes"] && p.done()
}

func runtimeTableMatches(text, keyspace string, table tableEvidence) bool {
	tokens, ok := descriptorTokens(text)
	if !ok {
		return false
	}
	p := descriptorParser{tokens: tokens}
	if !p.take("CREATE") || !p.take("TABLE") || !p.identifier(keyspace) || !p.take(".") || !p.identifier(table.Name) || p.pos >= len(tokens) {
		return false
	}
	start := tokens[p.pos].start
	if !p.take("(") {
		return false
	}
	depth := 1
	for p.pos < len(tokens) && depth > 0 {
		switch {
		case p.take("("):
			depth++
		case p.take(")"):
			depth--
		default:
			p.pos++
		}
	}
	if depth != 0 {
		return false
	}
	end := tokens[p.pos-1].end
	// Reuse the production closed table grammar for columns and ordered keys.
	// The protected journal uses the same grammar with a temporary safe name.
	compiled, err := compileStatement([]byte("CREATE TABLE \"runtime_table\" " + text[start:end]))
	if err != nil {
		return false
	}
	compiled.Name = table.Name
	if !table.matches(compiled) || !p.take("WITH") {
		return false
	}
	seen := map[string]bool{}
	for {
		if p.pos >= len(tokens) || tokens[p.pos].kind != 'w' {
			return false
		}
		key := strings.ToLower(tokens[p.pos].text)
		p.pos++
		if seen[key] {
			return false
		}
		seen[key] = true
		if key == "clustering" {
			if !p.take("ORDER") || !p.take("BY") || !p.take("(") {
				return false
			}
			for i, name := range compiled.ClusteringKey {
				if i > 0 && !p.take(",") {
					return false
				}
				if !p.identifier(name) || !p.take("ASC") {
					return false
				}
			}
			if len(compiled.ClusteringKey) == 0 || !p.take(")") {
				return false
			}
		} else {
			if !p.take("=") {
				return false
			}
			start := p.pos
			if !p.optionValue() {
				return false
			}
			value := tokens[start:p.pos]
			switch key {
			case "id":
				if !singleDescriptorToken(value, 'w', table.ID) {
					return false
				}
			case "default_time_to_live":
				if !singleDescriptorToken(value, 'w', "0") {
					return false
				}
			case "gc_grace_seconds":
				if !singleDescriptorToken(value, 'w', "864000") {
					return false
				}
			case "cdc":
				if !singleDescriptorToken(value, 'w', "false") {
					return false
				}
			case "comment":
				if !singleDescriptorToken(value, 's', "") {
					return false
				}
			case "extensions":
				if len(value) != 2 || !singleDescriptorToken(value[:1], 'p', "{") || !singleDescriptorToken(value[1:], 'p', "}") {
					return false
				}
			}
		}
		if !p.take("AND") {
			break
		}
	}
	return seen["id"] && seen["default_time_to_live"] && seen["gc_grace_seconds"] && seen["cdc"] && seen["comment"] && seen["extensions"] && (len(compiled.ClusteringKey) == 0 || seen["clustering"]) && p.done()
}

func singleDescriptorToken(tokens []descriptorToken, kind byte, text string) bool {
	return len(tokens) == 1 && tokens[0].kind == kind && tokens[0].text == text
}

// Values are structurally consumed, never searched for keywords. This accepts
// server-rendered scalar/map/list options without interpreting their contents.
func (p *descriptorParser) optionValue() bool {
	if p.pos >= len(p.tokens) {
		return false
	}
	start := p.pos
	var stack []string
	for p.pos < len(p.tokens) {
		t := p.tokens[p.pos]
		if len(stack) == 0 && (t.kind == 'p' && t.text == ";" || t.kind == 'w' && strings.EqualFold(t.text, "AND")) {
			break
		}
		if t.kind == 'p' {
			switch t.text {
			case "{":
				stack = append(stack, "}")
			case "[":
				stack = append(stack, "]")
			case "}", "]":
				if len(stack) == 0 || stack[len(stack)-1] != t.text {
					return false
				}
				stack = stack[:len(stack)-1]
			case ".", ":", ",":
			default:
				return false
			}
		}
		p.pos++
		if len(stack) > 16 {
			return false
		}
	}
	return p.pos > start && len(stack) == 0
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
