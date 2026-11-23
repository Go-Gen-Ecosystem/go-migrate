// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cqlschema

import (
	"strings"
	"testing"
	"unsafe"
)

func TestCatalogRetainedIdentifiersAndTypesDoNotPinSource(t *testing.T) {
	// Exercise the exact production retention boundary over a large source
	// allocation, including nativeType's lowercase no-conversion fast path.
	backing := strings.Repeat(" ", 32<<10) + "events text"
	p := tableParser{scan: scanner{input: backing}, reserved: func(string) bool { return false }}
	p.advance()
	name, ok := p.identifier(48)
	if !ok {
		t.Fatal("identifier fixture invalid")
	}
	typeName, ok := nativeType(p.current)
	if !ok {
		t.Fatal("type fixture invalid")
	}
	start := uintptr(unsafe.Pointer(unsafe.StringData(backing)))
	end := start + uintptr(len(backing))
	for _, value := range []string{name, typeName} {
		address := uintptr(unsafe.Pointer(unsafe.StringData(value)))
		if address >= start && address < end {
			t.Fatal("retained catalog value pins full source allocation")
		}
	}
}
