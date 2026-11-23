// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner

import (
	"strings"

	"github.com/cloudspannerecosystem/memefish"
	"github.com/cloudspannerecosystem/memefish/ast"
)

// Only the database-admin GetDatabaseDdl snapshot can establish absence.
// A role-filtered INFORMATION_SCHEMA result can omit an existing object.
func findTableDDL(statements []string, table string) (string, bool, error) {
	index, err := indexTables(statements)
	if err != nil {
		return "", false, err
	}
	return index.lookup(table)
}

type tableObject struct {
	name, ddl string
}

// The empty object represents either a non-table name or an ambiguous name.
type tableIndex map[string]tableObject

func (index tableIndex) lookup(name string) (string, bool, error) {
	object, exists := index[strings.ToLower(name)]
	if exists && (object.name != name || object.ddl == "") {
		return "", false, ErrTableEvidence
	}
	return object.ddl, exists, nil
}

func (index tableIndex) add(name, ddl string) {
	key := strings.ToLower(name)
	if _, exists := index[key]; exists {
		index[key] = tableObject{}
		return
	}
	index[key] = tableObject{name, ddl}
}

// Parse each admin statement once even when the history has thousands of
// applied tables. The first profile addresses only the database default schema.
func indexTables(statements []string) (tableIndex, error) {
	index := make(tableIndex, len(statements))
	for _, sql := range statements {
		ddl, err := memefish.ParseDDL("", sql)
		if err != nil {
			return nil, ErrTableEvidence
		}
		switch obj := ddl.(type) {
		case *ast.CreateTable:
			if len(obj.Name.Idents) != 1 {
				continue
			}
			index.add(obj.Name.Idents[0].Name, sql)
			for _, alias := range obj.Synonyms {
				index.add(alias.Name.Name, "")
			}
			for _, constraint := range obj.TableConstraints {
				if constraint.Name != nil {
					index.add(constraint.Name.Name, "")
				}
			}
		case *ast.CreateView:
			index.reservePath(obj.Name)
		case *ast.CreateIndex:
			index.reservePath(obj.Name)
		case *ast.CreateSearchIndex:
			index.reservePath(obj.Name)
		case *ast.CreateVectorIndex:
			index.add(obj.Name.Name, "")
		case *ast.CreateSequence:
			index.reservePath(obj.Name)
		case *ast.CreateSchema:
			index.add(obj.Name.Name, "")
		case *ast.CreateChangeStream:
			index.add(obj.Name.Name, "")
		case *ast.CreateFunction:
			index.reservePath(obj.Name)
		case *ast.CreateQueue:
			index.reservePath(obj.Name)
		case *ast.CreateModel:
			index.add(obj.Name.Name, "")
		case *ast.CreatePropertyGraph:
			index.add(obj.Name.Name, "")
		}
	}
	return index, nil
}

func (index tableIndex) reservePath(path *ast.Path) {
	if len(path.Idents) == 1 {
		index.add(path.Idents[0].Name, "")
	}
}

func referencesTable(path *ast.Path, table string) bool {
	return path != nil && len(path.Idents) == 1 && strings.EqualFold(path.Idents[0].Name, table)
}

// A DROP can affect schema objects defined outside the CREATE text. Only
// approve it if every independent definition can be excluded as a dependency.
func checkDropDependencies(statements []string, table string) error {
	for _, sql := range statements {
		ddl, err := memefish.ParseDDL("", sql)
		if err != nil || !independentOf(ddl, table) {
			return ErrTableEvidence
		}
	}
	return nil
}

func independentOf(ddl ast.DDL, table string) bool {
	switch obj := ddl.(type) {
	case *ast.CreateTable:
		if obj.Cluster != nil && referencesTable(obj.Cluster.TableName, table) {
			return false
		}
		for _, constraint := range obj.TableConstraints {
			fk, ok := constraint.Constraint.(*ast.ForeignKey)
			if ok && referencesTable(fk.ReferenceTable, table) {
				return false
			}
		}
		return true
	case *ast.CreateIndex:
		return !referencesTable(obj.TableName, table) && (obj.InterleaveIn == nil || !strings.EqualFold(obj.InterleaveIn.TableName.Name, table))
	case *ast.CreateVectorIndex:
		return !strings.EqualFold(obj.TableName.Name, table)
	case *ast.CreateSearchIndex:
		return !referencesTable(obj.TableName, table) && (obj.Interleave == nil || !strings.EqualFold(obj.Interleave.TableName.Name, table))
	case *ast.CreateView:
		// Include nested subqueries and table-valued function arguments.
		// A same-named alias may conservatively require manual review.
		independent := true
		ast.Inspect(obj.Query, func(node ast.Node) bool {
			if id, ok := node.(*ast.Ident); ok && strings.EqualFold(id.Name, table) {
				independent = false
			}
			return independent
		})
		return independent
	case *ast.CreateChangeStream:
		// A stream FOR ALL includes the table even without a reference by name.
		if obj.For == nil {
			return true
		}
		selected, ok := obj.For.(*ast.ChangeStreamForTables)
		if !ok {
			return false
		}
		for _, entry := range selected.Tables {
			if strings.EqualFold(entry.TableName.Name, table) {
				return false
			}
		}
		return true
	case *ast.CreateSchema, *ast.CreateDatabase, *ast.AlterDatabase, *ast.CreateSequence, *ast.CreateLocalityGroup:
		return true
	default:
		return false
	}
}
