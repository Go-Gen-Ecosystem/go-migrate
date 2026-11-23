// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package lint

import "strings"

// Redshift transaction behavior differs from PostgreSQL:
// https://docs.aws.amazon.com/redshift/latest/dg/r_TRUNCATE.html
// https://docs.aws.amazon.com/redshift/latest/dg/r_ALTER_TABLE_APPEND.html
// https://docs.aws.amazon.com/redshift/latest/dg/r_VACUUM_command.html
// Read only command headers, keeping quoted names and literal bodies opaque.
// This is a lint matcher for documented forms, not a complete SQL validator.
func (c *stmtCtx) parseRedshiftCommands(sql string) {
	h := pgHeader{sql}
	switch strings.ToUpper(h.next()) {
	case "TRUNCATE":
		h.take("TABLE")
		c.truncate = redshiftRelation(&h) && redshiftEnd(&h)
	case "ALTER":
		if !h.take("TABLE") || !redshiftRelation(&h) || !h.take("APPEND") || !h.take("FROM") || !redshiftRelation(&h) {
			return
		}
		if !h.take("IGNOREEXTRA") {
			h.take("FILLTARGET")
		}
		c.appendRows = redshiftEnd(&h)
	case "VACUUM":
		c.vacuum = true
	}
}

// Redshift permits #temporary relation names in addition to ordinary and
// double-quoted identifiers. Qualification is tokenized, so quoted dots or
// words such as "APPEND FROM" cannot turn a name into a command clause.
func redshiftRelation(h *pgHeader) bool {
	h.take("#")
	if !redshiftName(h.next()) {
		return false
	}
	for h.take(".") {
		if !redshiftName(h.next()) {
			return false
		}
	}
	return true
}

func redshiftName(token string) bool {
	// PostgresToken also keeps E'...' and U&'...' literals together. Their
	// alphabetic prefixes must not make them look like relation identifiers.
	if token != "" && token[0] != '"' && strings.ContainsRune(token, '\'') {
		return false
	}
	return pgName(token) != ""
}

func redshiftEnd(h *pgHeader) bool {
	h.take(";")
	return h.next() == ""
}
