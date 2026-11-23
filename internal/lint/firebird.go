// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package lint

import "strings"

// Firebird 5.0 Language Reference, RECREATE TABLE and autonomous transactions:
// https://firebirdsql.org/file/documentation/chunk/en/refdocs/fblangref50/fblangref50-ddl-tbl.html
// https://www.firebirdsql.org/file/documentation/chunk/en/refdocs/fblangref50/fblangref50-psql-coding.html
// Only tokenize script.Code output: Firebird Q literals and nonnested comments
// differ from PostgreSQL, while its already-masked code can share these tokens.
func (c *stmtCtx) parseFirebirdCommands(code string) {
	h := pgHeader{sql: code}
	c.autonomous = firebirdPSQL(h) && firebirdAutonomous(h)
	command := h.next()
	switch {
	case firebirdWord(command, "RECREATE"), firebirdWord(command, "CREATE"):
		if h.take("GLOBAL") && !h.take("TEMPORARY") {
			return
		}
		if !h.take("TABLE") {
			return
		}
		c.table = firebirdName(h.next())
		if c.table == "" {
			return
		}
		if h.take("EXTERNAL") {
			h.take("FILE")
			if h.next() != "''" {
				return
			}
		}
		if !h.take("(") {
			return
		}
		c.recreateTable = firebirdWord(command, "RECREATE")
		c.createsTable = !c.recreateTable
	case firebirdWord(command, "ALTER"):
		if h.take("TABLE") {
			c.table = firebirdName(h.next())
			if c.table != "" {
				c.actions = firebirdActions(h.sql)
			}
		}
	case firebirdWord(command, "DELETE"):
		if h.take("FROM") && firebirdName(h.next()) != "" {
			c.unbounded = firebirdUnbounded(h)
		}
	case firebirdWord(command, "UPDATE"):
		// UPDATE OR INSERT is an upsert, not an unqualified whole-table UPDATE.
		if h.take("OR") {
			return
		}
		if firebirdName(h.next()) != "" {
			c.unbounded = firebirdUnbounded(h)
		}
	}
}

func firebirdName(token string) string {
	if len(token) >= 2 && token[0] == '"' && token[len(token)-1] == '"' {
		return strings.ReplaceAll(token[1:len(token)-1], `""`, `"`)
	}
	if token == "" {
		return ""
	}
	for i, c := range []byte(token) {
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !letter && (i == 0 || c != '_' && c != '$' && (c < '0' || c > '9')) {
			return ""
		}
	}
	return strings.ToUpper(token)
}

func firebirdWord(token, keyword string) bool {
	return len(token) == len(keyword) && strings.EqualFold(token, keyword)
}

func firebirdPSQL(h pgHeader) bool {
	switch command := h.next(); {
	case firebirdWord(command, "EXECUTE"):
		return h.take("BLOCK")
	case firebirdWord(command, "CREATE"):
		if h.take("OR") && !h.take("ALTER") {
			return false
		}
	case firebirdWord(command, "ALTER"), firebirdWord(command, "RECREATE"):
	default:
		return false
	}
	object := h.next()
	return firebirdWord(object, "PROCEDURE") || firebirdWord(object, "FUNCTION") || firebirdWord(object, "TRIGGER") || firebirdWord(object, "PACKAGE")
}

func firebirdAutonomous(h pgHeader) bool {
	var previous [3]string
	executeStatement := false
	for token := h.next(); token != ""; token = h.next() {
		if token == ";" {
			executeStatement = false
		}
		if firebirdWord(previous[2], "EXECUTE") && firebirdWord(token, "STATEMENT") {
			executeStatement = true
		}
		if firebirdWord(previous[0], "IN") && firebirdWord(previous[1], "AUTONOMOUS") && firebirdWord(previous[2], "TRANSACTION") && firebirdWord(token, "DO") {
			return true
		}
		if executeStatement && firebirdWord(previous[1], "WITH") && firebirdWord(previous[2], "AUTONOMOUS") && firebirdWord(token, "TRANSACTION") {
			return true
		}
		previous[0], previous[1], previous[2] = previous[1], previous[2], token
	}
	return false
}

func firebirdUnbounded(h pgHeader) bool {
	depth := 0
	for token := h.next(); token != ""; token = h.next() {
		switch token {
		case "(":
			depth++
		case ")":
			depth--
		}
		if depth == 0 && (firebirdWord(token, "WHERE") || firebirdWord(token, "ROWS")) {
			return false
		}
	}
	return true
}

// Commas or parentheses inside quoted identifiers are single opaque tokens.
func firebirdActions(code string) []string {
	h := pgHeader{sql: code}
	depth, start := 0, 0
	var actions []string
	for token := h.next(); token != ""; token = h.next() {
		switch token {
		case "(":
			depth++
		case ")":
			depth--
		case ",":
			if depth == 0 {
				end := len(code) - len(h.sql) - 1
				actions = append(actions, normalizeCode(code[start:end]))
				start = end + 1
			}
		}
	}
	return append(actions, normalizeCode(code[start:]))
}
