// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package cqlname defines the native Cassandra application namespace profile.
package cqlname

import "strings"

// ValidKeyspace reports whether name is an explicit application keyspace.
// Names retain their case and exclude Cassandra's protected system keyspaces.
func ValidKeyspace(name string) bool {
	if len(name) == 0 || len(name) > 48 {
		return false
	}
	if len(name) >= 6 && strings.EqualFold(name[:6], "system") && (len(name) == 6 || name[6] == '_') {
		return false
	}
	for _, c := range name {
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
