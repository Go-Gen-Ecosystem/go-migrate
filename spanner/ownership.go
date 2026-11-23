// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cloudspannerecosystem/memefish"
	"github.com/cloudspannerecosystem/memefish/ast"
	"github.com/cloudspannerecosystem/memefish/token"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
)

// OwnershipMode selects the GoogleSQL emitted for a new table installation.
type OwnershipMode string

const (
	// Marked includes a named, nonrestrictive CHECK in the approved CREATE.
	Marked OwnershipMode = "marked"
	// PreserveDDL submits the authored CREATE and disables automatic rollback.
	PreserveDDL OwnershipMode = "preserve-ddl"
)

func (m OwnershipMode) warning() string {
	switch m {
	case Marked:
		return "This table uses a named ownership CHECK. Automatic rollback requires the recorded marker and schema. Reserve an exclusive schema-change window for rollback. An administrator can copy the marker."
	case PreserveDDL:
		return "The CREATE preserves the authored schema. Automatic rollback is disabled for this installation."
	default:
		return ""
	}
}

var markerName = regexp.MustCompile("^gm_own_[0-9a-f]{64}$")

// The epoch and monotonic revision distinguish separate installations of the
// same table. This visible identifier is evidence for cooperating writers.
func markerFor(target, epoch string, revision int64, version, checksum string) string {
	return "gm_own_" + fieldhash.Sum("go-migrate/spanner/table-marker/v1", target, epoch, strconv.FormatInt(revision, 10), version, checksum)
}

// submissionText removes script separators outside tokens. The Spanner DDL
// API expects one statement per element. Preserve all other text, including
// comments containing semicolons. compileSource has already validated input.
func submissionText(input string) string {
	if !strings.Contains(input, ";") {
		return input
	}
	lex := memefish.Lexer{File: &token.File{Buffer: input}}
	var out strings.Builder
	start := 0
	for lex.NextToken() == nil {
		if lex.Token.Kind == token.TokenEOF {
			break
		}
		if lex.Token.Kind == ";" {
			out.WriteString(input[start:int(lex.Token.Pos)])
			start = int(lex.Token.End)
		}
	}
	if start == 0 {
		return input
	}
	out.WriteString(input[start:])
	return out.String()
}

func createSQL(up Statement, mode OwnershipMode, marker string) (string, error) {
	if !up.isCreate || !up.valid() {
		return "", migrate.ErrInvalidArgument
	}
	switch mode {
	case Marked:
		if markerName.MatchString(marker) {
			return up.render(marker), nil
		}
	case PreserveDDL:
		if marker == "" && up.authoredSQL != "" {
			return up.authoredSQL, nil
		}
	}
	return "", migrate.ErrInvalidArgument
}

// ErrTableEvidence indicates that the server schema no longer establishes
// that the requested action applies to the recorded table.
var ErrTableEvidence = errors.New("cannot verify Spanner table ownership or definition")

func verifyTableDefinition(actualSQL, expectedCreateSQL, marker string) error {
	if marker != "" && !markerName.MatchString(marker) {
		return ErrTableEvidence
	}
	expected, err := tableDefinition(expectedCreateSQL, marker)
	if err != nil {
		return err
	}
	actual, err := tableDefinition(actualSQL, marker)
	if err != nil || actual.Table != expected.Table || !slices.Equal(actual.Columns, expected.Columns) || !slices.Equal(actual.PrimaryKey, expected.PrimaryKey) {
		return ErrTableEvidence
	}
	return nil
}

func tableDefinition(ddl, marker string) (Statement, error) {
	// Server formatting and an added marker can exceed the source file limit.
	if len(ddl) > 2*nativecatalog.MaxFileBytes || !utf8.ValidString(ddl) || !admitLexical(ddl) {
		return Statement{}, ErrTableEvidence
	}
	node, err := memefish.ParseDDL("", ddl)
	if err != nil {
		return Statement{}, ErrTableEvidence
	}
	table, ok := node.(*ast.CreateTable)
	if !ok {
		return Statement{}, ErrTableEvidence
	}
	if marker != "" {
		if len(table.PrimaryKeys) == 0 || table.PrimaryKeys[0].Name == nil || len(table.TableConstraints) != 1 ||
			!isOwnershipCheck(table.TableConstraints[0], marker, table.PrimaryKeys[0].Name.Name) {
			return Statement{}, ErrTableEvidence
		}
		table.TableConstraints = nil
	}
	shape, err := compileDDL(table)
	if err != nil {
		return Statement{}, ErrTableEvidence
	}
	return shape, nil
}

func isOwnershipCheck(constraint *ast.TableConstraint, marker, key string) bool {
	if constraint.Name == nil || constraint.Name.Name != marker {
		return false
	}
	check, ok := constraint.Constraint.(*ast.Check)
	if !ok {
		return false
	}
	either, ok := ungroup(check.Expr).(*ast.BinaryExpr)
	return ok && either.Op == ast.OpOr && isKeyNull(either.Left, key, false) && isKeyNull(either.Right, key, true)
}

func isKeyNull(expr ast.Expr, key string, not bool) bool {
	test, ok := ungroup(expr).(*ast.IsNullExpr)
	if !ok || test.Not != not {
		return false
	}
	col, ok := ungroup(test.Left).(*ast.Ident)
	return ok && col.Name == key
}

func ungroup(expr ast.Expr) ast.Expr {
	for {
		group, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = group.Expr
	}
}
