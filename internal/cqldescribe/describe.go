// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package cqldescribe reads bounded native CQL descriptors, keeping literals opaque.
package cqldescribe

import (
	"strings"
	"unicode/utf8"

	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
)

// MaxBytes bounds one native runtime descriptor.
const MaxBytes = 128 << 10

// Token represents bounded native CQL descriptor structure, keeping quoted
// literals opaque so option contents cannot masquerade as UUID/column evidence.
type Token struct {
	Text       string
	Kind       byte // w: word/number, i: quoted identifier, s: string, p: punctuation
	Start, End int
}

// Tokenize rejects unclosed literals and unsupported punctuation.
func Tokenize(text string) ([]Token, bool) {
	if len(text) == 0 || len(text) > MaxBytes || !utf8.ValidString(text) {
		return nil, false
	}
	var tokens []Token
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
			tokens = append(tokens, Token{value.String(), kind, start, i})
		case strings.ContainsRune("().,;={}:[]", rune(text[i])):
			i++
			tokens = append(tokens, Token{text[start:i], 'p', start, i})
		default:
			for i < len(text) && (cqlschema.NameByte(text[i]) || text[i] == '-') {
				i++
			}
			if i == start {
				return nil, false
			}
			tokens = append(tokens, Token{text[start:i], 'w', start, i})
		}
		if len(tokens) > 16384 {
			return nil, false
		}
	}
	return tokens, true
}

// Parser consumes descriptor tokens without interpreting literal contents as code.
type Parser struct {
	Tokens []Token
	Pos    int
}

// Take consumes one keyword or punctuation token.
func (p *Parser) Take(text string) bool {
	if p.Pos >= len(p.Tokens) || p.Tokens[p.Pos].Kind == 's' || p.Tokens[p.Pos].Kind == 'i' || !strings.EqualFold(p.Tokens[p.Pos].Text, text) {
		return false
	}
	p.Pos++
	return true
}

// Identifier checks quoted case preservation and unquoted case folding.
func (p *Parser) Identifier(want string) bool {
	if p.Pos >= len(p.Tokens) {
		return false
	}
	token := p.Tokens[p.Pos]
	if token.Kind != 'i' && token.Kind != 'w' || token.Kind == 'w' && strings.ToLower(token.Text) != want || token.Kind == 'i' && token.Text != want {
		return false
	}
	p.Pos++
	return true
}

// Done accepts only optional final semicolon and end of input.
func (p *Parser) Done() bool { p.Take(";"); return p.Pos == len(p.Tokens) }

// SingleToken checks exactly one typed value.
func SingleToken(tokens []Token, kind byte, text string) bool {
	return len(tokens) == 1 && tokens[0].Kind == kind && tokens[0].Text == text
}

// OptionValue consumes a structured scalar/map/list value, keeping literal
// contents opaque rather than searching them for keywords.
func (p *Parser) OptionValue() bool {
	if p.Pos >= len(p.Tokens) {
		return false
	}
	start := p.Pos
	var stack []string
	for p.Pos < len(p.Tokens) {
		t := p.Tokens[p.Pos]
		if len(stack) == 0 && (t.Kind == 'p' && t.Text == ";" || t.Kind == 'w' && strings.EqualFold(t.Text, "AND")) {
			break
		}
		if t.Kind == 'p' {
			switch t.Text {
			case "{":
				stack = append(stack, "}")
			case "[":
				stack = append(stack, "]")
			case "}", "]":
				if len(stack) == 0 || stack[len(stack)-1] != t.Text {
					return false
				}
				stack = stack[:len(stack)-1]
			case ".", ":", ",":
			default:
				return false
			}
		}
		p.Pos++
		if len(stack) > 16 {
			return false
		}
	}
	return p.Pos > start && len(stack) == 0
}

// TableBody validates a qualified CREATE TABLE prefix and balanced definition.
// The returned parser begins immediately after that definition.
func TableBody(text, keyspace, name string) (string, *Parser, bool) {
	tokens, ok := Tokenize(text)
	if !ok {
		return "", nil, false
	}
	p := &Parser{Tokens: tokens}
	if !p.Take("CREATE") || !p.Take("TABLE") || !p.Identifier(keyspace) || !p.Take(".") || !p.Identifier(name) || p.Pos >= len(tokens) {
		return "", nil, false
	}
	start := tokens[p.Pos].Start
	if !p.Take("(") {
		return "", nil, false
	}
	depth := 1
	for p.Pos < len(tokens) && depth > 0 {
		switch {
		case p.Take("("):
			depth++
		case p.Take(")"):
			depth--
		default:
			p.Pos++
		}
	}
	if depth != 0 {
		return "", nil, false
	}
	return text[start:tokens[p.Pos-1].End], p, true
}

// StringMap accepts only a closed string-key/string-value map with unique keys.
func StringMap(tokens []Token) (map[string]string, bool) {
	p := Parser{Tokens: tokens}
	if !p.Take("{") {
		return nil, false
	}
	out := make(map[string]string)
	if p.Take("}") {
		return out, p.Pos == len(tokens)
	}
	for {
		if p.Pos >= len(tokens) || tokens[p.Pos].Kind != 's' {
			return nil, false
		}
		key := tokens[p.Pos].Text
		p.Pos++
		if _, duplicate := out[key]; duplicate || !p.Take(":") || p.Pos >= len(tokens) || tokens[p.Pos].Kind != 's' {
			return nil, false
		}
		out[key] = tokens[p.Pos].Text
		p.Pos++
		if p.Take("}") {
			return out, p.Pos == len(tokens)
		}
		if !p.Take(",") {
			return nil, false
		}
	}
}
