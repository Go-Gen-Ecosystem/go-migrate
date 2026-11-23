// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package spannername validates the Spanner resource path used by connections
// and migration approvals.
package spannername

import "regexp"

var database = regexp.MustCompile(`^projects/[a-z0-9][a-z0-9.:\-]*/instances/[a-z][a-z0-9-]*/databases/[a-z][a-z0-9_-]*$`)

// ValidDatabase reports whether resource has the shape of a full database name.
func ValidDatabase(resource string) bool {
	return database.MatchString(resource)
}
