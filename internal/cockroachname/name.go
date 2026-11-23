// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package cockroachname defines the native CockroachDB namespace profile.
package cockroachname

import "strings"

// ValidIdentifier reports whether name has the compiler's bounded ASCII shape.
func ValidIdentifier(name string) bool {
	if len(name) == 0 || len(name) > 63 {
		return false
	}
	for i, c := range []byte(name) {
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// ValidSchema excludes system schemas while preserving application name case.
func ValidSchema(name string) bool {
	return ValidIdentifier(name) && !strings.EqualFold(name, "system") && !strings.EqualFold(name, "crdb_internal") && !strings.EqualFold(name, "information_schema") && (len(name) < 3 || !strings.EqualFold(name[:3], "pg_"))
}
