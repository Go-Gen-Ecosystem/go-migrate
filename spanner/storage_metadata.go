// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner

import (
	"slices"

	"github.com/cloudspannerecosystem/memefish"
	"github.com/cloudspannerecosystem/memefish/ast"
)

// verifyControlSnapshot inspects the complete admin DDL snapshot, not a possibly
// filtered INFORMATION_SCHEMA query. Only the exact default-schema authority
// definition is accepted, without case collisions. Unrelated objects, views and
// monitoring change streams do not alter the coordinator row's CAS semantics.
func verifyControlSnapshot(statements []string) (bool, error) {
	definition, present, err := findTableDDL(statements, controlTable)
	if err != nil {
		return false, ErrControlState
	}
	if present {
		ddl, err := memefish.ParseDDL("", definition)
		if err != nil {
			return false, ErrControlState
		}
		create, isTable := ddl.(*ast.CreateTable)
		if !isTable {
			return false, ErrControlState
		}
		// Rename only the parsed evidence node to pass the existing scalar
		// compiler's reserved-name guard. Its strict field/option checks then
		// validate the entire definition; no rewritten SQL is executed.
		create.Name.Idents[0].Name = "CoordinatorEvidence"
		compiled, err := compileDDL(create)
		if err != nil || !compiled.isCreate || !slices.Equal(compiled.Columns, []Column{
			{Name: "Slot", Type: "STRING", Length: 16, NotNull: true},
			{Name: "Epoch", Type: "STRING", Length: 32, NotNull: true},
			{Name: "Generation", Type: "INT64", NotNull: true},
			{Name: "Payload", Type: "STRING", Length: -1, NotNull: true},
		}) || !slices.Equal(compiled.PrimaryKey, []KeyPart{{Name: "Slot"}}) {
			return false, ErrControlState
		}
	}
	return present, nil
}
