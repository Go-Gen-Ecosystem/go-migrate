// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// Kind identifies an admitted node schema operation.
type Kind string

const (
	// CreateRangeIndex creates a named node range index.
	CreateRangeIndex Kind = "create_range_index"
	// CreateUniqueConstraint creates a named node property uniqueness constraint.
	CreateUniqueConstraint Kind = "create_unique_constraint"
	// DropIndex drops a named index.
	DropIndex Kind = "drop_index"
	// DropConstraint drops a named constraint.
	DropConstraint Kind = "drop_constraint"
)

// Statement is a typed schema change and its exact canonical Cypher. Properties
// retain their declared order. Drop operations have no label or properties: the
// executor verifies the existing named object's physical identity and schema.
type Statement struct {
	Kind       Kind
	Name       string
	Label      string
	Properties []string
	Cypher     string
}

const schemaIdentifier = "(?-i:(?:[A-Za-z_][A-Za-z0-9_]{0,127}|`[A-Za-z_][A-Za-z0-9_]{0,127}`))"
const schemaNode = "\\(\\s*(" + schemaIdentifier + ")\\s*:\\s*(" + schemaIdentifier + ")\\s*\\)"
const schemaProperty = schemaIdentifier + "\\s*\\.\\s*" + schemaIdentifier
const schemaProperties = schemaProperty + "(?:\\s*,\\s*" + schemaProperty + ")*"

var (
	rangeIndex        = regexp.MustCompile("(?is)^CREATE\\s+(?:RANGE\\s+)?INDEX\\s+(" + schemaIdentifier + ")\\s+FOR\\s*" + schemaNode + "\\s*ON\\s*\\(\\s*(" + schemaProperties + ")\\s*\\)$")
	uniqueConstraint  = regexp.MustCompile("(?is)^CREATE\\s+CONSTRAINT\\s+(" + schemaIdentifier + ")\\s+FOR\\s*" + schemaNode + "\\s*REQUIRE(\\s+" + schemaProperty + "\\s+|\\s*\\(\\s*" + schemaProperties + "\\s*\\)\\s*)IS\\s+UNIQUE$")
	dropSchema        = regexp.MustCompile("(?is)^DROP\\s+(INDEX|CONSTRAINT)\\s+(" + schemaIdentifier + ")$")
	propertyReference = regexp.MustCompile("^\\s*(" + schemaIdentifier + ")\\s*\\.\\s*(" + schemaIdentifier + ")\\s*$")
)

func compileStatement(data []byte) (Statement, error) {
	if !utf8.Valid(data) {
		return Statement{}, unsupportedSchema()
	}
	input := string(data)
	if strings.IndexByte(input, 0) >= 0 {
		return Statement{}, unsupportedSchema()
	}
	code, err := schemaCode(strings.TrimPrefix(input, "\ufeff"))
	if err != nil {
		return Statement{}, err
	}
	code = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(code), ";"))
	for i := range len(code) {
		if code[i] >= utf8.RuneSelf {
			return Statement{}, unsupportedSchema()
		}
	}
	if match := dropSchema.FindStringSubmatch(code); match != nil {
		kind := DropIndex
		if strings.EqualFold(match[1], "CONSTRAINT") {
			kind = DropConstraint
		}
		out := Statement{Kind: kind, Name: retainedIdentifier(match[2])}
		if protectedName(out.Name) {
			return Statement{}, unsupportedSchema()
		}
		out.Cypher = "DROP " + strings.ToUpper(match[1]) + " " + quoteIdentifier(out.Name)
		return out, nil
	}
	match, kind := rangeIndex.FindStringSubmatch(code), CreateRangeIndex
	if match == nil {
		match, kind = uniqueConstraint.FindStringSubmatch(code), CreateUniqueConstraint
	}
	if match == nil {
		return Statement{}, unsupportedSchema()
	}
	name, alias, label := retainedIdentifier(match[1]), identifierValue(match[2]), retainedIdentifier(match[3])
	if protectedName(name) || protectedName(label) {
		return Statement{}, unsupportedSchema()
	}
	properties, err := compileProperties(strings.TrimSpace(match[4]), alias)
	if err != nil {
		return Statement{}, err
	}
	out := Statement{Kind: kind, Name: name, Label: label, Properties: properties}
	refs := make([]string, len(properties))
	for i, property := range properties {
		refs[i] = "n." + quoteIdentifier(property)
	}
	pattern := " FOR (n:" + quoteIdentifier(label) + ")"
	if kind == CreateRangeIndex {
		out.Cypher = "CREATE RANGE INDEX " + quoteIdentifier(name) + pattern + " ON (" + strings.Join(refs, ", ") + ")"
	} else {
		out.Cypher = "CREATE CONSTRAINT " + quoteIdentifier(name) + pattern + " REQUIRE (" + strings.Join(refs, ", ") + ") IS UNIQUE"
	}
	return out, nil
}

func compileProperties(code, alias string) ([]string, error) {
	if strings.HasPrefix(code, "(") {
		code = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(code, "("), ")"))
	}
	parts := strings.Split(code, ",")
	if len(parts) == 0 || len(parts) > 16 {
		return nil, unsupportedSchema()
	}
	properties := make([]string, 0, len(parts))
	for _, part := range parts {
		match := propertyReference.FindStringSubmatch(part)
		if match == nil || identifierValue(match[1]) != alias {
			return nil, unsupportedSchema()
		}
		property := retainedIdentifier(match[2])
		if slices.Contains(properties, property) {
			return nil, unsupportedSchema()
		}
		properties = append(properties, property)
	}
	return properties, nil
}

func identifierValue(value string) string    { return strings.Trim(value, "`") }
func retainedIdentifier(value string) string { return strings.Clone(identifierValue(value)) }
func quoteIdentifier(value string) string    { return "`" + value + "`" }
func protectedName(value string) bool {
	return strings.EqualFold(value, "GoMigrateControl") || strings.HasPrefix(strings.ToLower(value), "gomigrate_")
}

func unsupportedSchema() error {
	return fmt.Errorf("expected one named node range index or uniqueness constraint CREATE/DROP without options or conditionals: %w", migrate.ErrInvalidArgument)
}

// This only removes Cypher comments while preserving token boundaries. The
// anchored schema patterns above admit the entire remaining statement; literals,
// parameters, procedures, data operations and additional commands cannot match.
func schemaCode(input string) (string, error) {
	if strings.IndexByte(input, '\r') >= 0 {
		input = strings.ReplaceAll(strings.ReplaceAll(input, "\r\n", "\n"), "\r", "\n")
	}
	if !strings.Contains(input, "/") {
		return input, nil
	}
	var out strings.Builder
	out.Grow(len(input))
	quoted := false
	for i := 0; i < len(input); i++ {
		if input[i] == '`' {
			out.WriteByte(input[i])
			if quoted && i+1 < len(input) && input[i+1] == '`' {
				i++
				out.WriteByte(input[i])
				continue
			}
			quoted = !quoted
			continue
		}
		if !quoted && i+1 < len(input) && input[i] == '/' {
			switch input[i+1] {
			case '/':
				for i < len(input) && input[i] != '\n' {
					i++
				}
				out.WriteByte(' ')
				continue
			case '*':
				end := strings.Index(input[i+2:], "*/")
				if end < 0 {
					return "", unsupportedSchema()
				}
				i += end + 3
				out.WriteByte(' ')
				continue
			}
		}
		out.WriteByte(input[i])
	}
	if quoted {
		return "", unsupportedSchema()
	}
	return out.String(), nil
}
