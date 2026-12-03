// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package pgwirename defines identifier rules for native PG-wire engines.
package pgwirename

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

// ValidCockroachSchema excludes system schemas while preserving application name case.
func ValidCockroachSchema(name string) bool {
	return ValidIdentifier(name) && !strings.EqualFold(name, "system") && !strings.EqualFold(name, "crdb_internal") && !strings.EqualFold(name, "information_schema") && (len(name) < 3 || !strings.EqualFold(name[:3], "pg_"))
}

// ValidYugabyteSchema excludes the YSQL system and migration control namespaces.
func ValidYugabyteSchema(name string) bool {
	return ValidIdentifier(name) && !YugabyteReservedObject(name) && !strings.EqualFold(name, "information_schema")
}

// ValidCrateDBSchema excludes protected, system and migration namespaces while
// preserving the case of application schema names.
func ValidCrateDBSchema(name string) bool {
	n := strings.ToLower(name)
	return ValidIdentifier(name) && !strings.HasPrefix(n, "_") && !strings.HasPrefix(n, "gomigrate_") && !strings.HasPrefix(n, "pg_") && n != "blob" && n != "sys" && n != "information_schema"
}

// YugabyteReservedObject reports a prefix reserved by the YSQL profile.
func YugabyteReservedObject(name string) bool {
	n := strings.ToLower(name)
	return strings.HasPrefix(n, "pg_") || strings.HasPrefix(n, "yb_") || strings.HasPrefix(n, "gomigrate_")
}
