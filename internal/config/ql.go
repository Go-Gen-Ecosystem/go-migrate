// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"errors"
	"strings"

	"github.com/go-gen-ecosystem/go-migrate/internal/localdbpath"
)

// QLDriver selects the scoped native file-backed QL migration runner.
const QLDriver = "ql"

// ErrQLConfig excludes filenames, URI options and supplied credential values.
var ErrQLConfig = errors.New("native QL requires driver ql and one plain local disk filename without URI, credentials, options or cluster selectors")

func qlScheme(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(lower, "ql:") || strings.HasPrefix(lower, "ql2:") || strings.HasPrefix(lower, "ql-mem:")
}

func qlSelected(db Database) bool {
	return strings.EqualFold(strings.TrimSpace(db.Driver), QLDriver) || qlScheme(db.DSN) || db.DSN == "" && qlScheme(db.Name)
}

// QLFilename resolves only local syntax; the native runner owns file opening.
// An explicit DSN takes precedence over Name without expanding unused fields.
func QLFilename(db Database) (string, error) {
	if !strings.EqualFold(strings.TrimSpace(db.Driver), QLDriver) || db.Host != "" || db.Port != 0 || db.User != "" || db.Password != "" || db.SSLMode != "" || db.Cluster != "" || len(db.Params) != 0 || db.MaxOpenConns != 0 || db.ConnectTimeout < 0 {
		return "", ErrQLConfig
	}
	path := db.DSN
	if path == "" {
		path = db.Name
	}
	resolved, ok := localdbpath.Resolve(path)
	if !ok {
		return "", ErrQLConfig
	}
	return resolved, nil
}
