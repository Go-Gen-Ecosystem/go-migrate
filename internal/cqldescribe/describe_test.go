// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cqldescribe

import (
	"reflect"
	"strings"
	"testing"
)

func TestOpaqueDescriptorTokensAndTableBody(t *testing.T) {
	text := `CREATE TABLE "Mixed".events (id uuid, PRIMARY KEY (id)) WITH comment = 'AND ID = ''foreign''' AND extensions = {};`
	body, p, ok := TableBody(text, "Mixed", "events")
	if !ok || body != "(id uuid, PRIMARY KEY (id))" || !p.Take("WITH") || !p.Take("comment") || !p.Take("=") {
		t.Fatal("qualified table prefix rejected")
	}
	start := p.Pos
	if !p.OptionValue() || !SingleToken(p.Tokens[start:p.Pos], 's', "AND ID = 'foreign'") || !p.Take("AND") || !p.Take("extensions") || !p.Take("=") {
		t.Fatal("literal interpreted as code")
	}
	start = p.Pos
	if !p.OptionValue() || !p.Done() {
		t.Fatal("closed options rejected")
	}
	m, ok := StringMap(p.Tokens[start : p.Pos-1])
	if !ok || len(m) != 0 {
		t.Fatal("empty map rejected")
	}
	for _, bad := range []string{`CREATE TABLE Mixed.events (id uuid)`, text + " DROP TABLE other;", `'unclosed`, strings.Repeat("x", MaxBytes+1)} {
		_, parser, ok := TableBody(bad, "Mixed", "events")
		if bad == text+" DROP TABLE other;" {
			if ok && parser.Done() {
				t.Fatal("trailing statement accepted")
			}
			continue
		}
		if ok {
			t.Fatalf("invalid prefix accepted: %q", bad[:min(len(bad), 40)])
		}
	}
}

func TestClosedStringMap(t *testing.T) {
	tokens, ok := Tokenize(`{'mode':'timeout','propagation_delay_in_seconds':'3600'}`)
	if !ok {
		t.Fatal("fixture")
	}
	got, ok := StringMap(tokens)
	if !ok || !reflect.DeepEqual(got, map[string]string{"mode": "timeout", "propagation_delay_in_seconds": "3600"}) {
		t.Fatal(got)
	}
	for _, bad := range []string{`{'mode':'timeout','mode':'repair'}`, `{'mode': true}`, `{'mode':'timeout'} AND id=1`, `{'mode':'timeout'`, `{'mode':'timeout'};`} {
		tokens, ok := Tokenize(bad)
		if ok {
			if _, ok := StringMap(tokens); ok {
				t.Fatal("malformed map admitted", bad)
			}
		}
	}
}
