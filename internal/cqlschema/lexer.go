// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cqlschema

import "strings"

type cqlToken struct {
	text                string
	quoted, punctuation bool
}

// This scanner admits only identifiers, scalar-type words and punctuation used
// by the closed table grammar. Comments separate tokens; their contents never
// become CQL or error text. No literals, escapes, bindings or qualified names.
type scanner struct {
	input    string
	position int
	bad      bool
}

func (s *scanner) next() cqlToken {
	if !s.skip() {
		return cqlToken{}
	}
	start := s.position
	c := s.input[start]
	if strings.ContainsRune("(),;", rune(c)) {
		s.position++
		return cqlToken{text: s.input[start:s.position], punctuation: true}
	}
	if c == '"' {
		s.position++
		start = s.position
		for s.position < len(s.input) && NameByte(s.input[s.position]) {
			s.position++
		}
		if start == s.position || s.position >= len(s.input) || s.input[s.position] != '"' {
			s.bad = true
			return cqlToken{}
		}
		text := s.input[start:s.position]
		s.position++
		return cqlToken{text: text, quoted: true}
	}
	if letter(c) {
		s.position++
		for s.position < len(s.input) && NameByte(s.input[s.position]) {
			s.position++
		}
		return cqlToken{text: s.input[start:s.position]}
	}
	s.bad = true
	return cqlToken{}
}

func (s *scanner) skip() bool {
	for s.position < len(s.input) {
		switch s.input[s.position] {
		case ' ', '\t', '\n', '\r', '\f':
			s.position++
			continue
		}
		remaining := s.input[s.position:]
		if strings.HasPrefix(remaining, "--") || strings.HasPrefix(remaining, "//") {
			for s.position < len(s.input) && s.input[s.position] != '\r' && s.input[s.position] != '\n' {
				s.position++
			}
			continue
		}
		if strings.HasPrefix(remaining, "/*") {
			end := strings.Index(remaining[2:], "*/")
			if end < 0 {
				s.bad = true
				return false
			}
			s.position += end + 4
			continue
		}
		return !s.bad
	}
	return false
}

func letter(c byte) bool { return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' }

// NameByte reports an admitted ASCII identifier byte after the first character.
func NameByte(c byte) bool { return letter(c) || c >= '0' && c <= '9' || c == '_' }
