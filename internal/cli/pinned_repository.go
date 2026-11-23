// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

type pinnedRepository struct {
	namespace, repository, commit, dir string
}

func parsePinnedRepository(spec, flag, names string, pattern *regexp.Regexp) (pinnedRepository, error) {
	parts := pattern.FindStringSubmatch(spec)
	if parts == nil || parts[2] == "." || parts[2] == ".." {
		// Never echo malformed input, which could contain credentials.
		return pinnedRepository{}, fmt.Errorf("%s requires %s@<full-40-hex-commit>[:directory]: %w", flag, names, migrate.ErrInvalidArgument)
	}
	dir := parts[4]
	if dir != "" && (!fs.ValidPath(dir) || strings.ContainsAny(dir, `\:`)) {
		return pinnedRepository{}, fmt.Errorf("%s directory must be a relative slash-separated path without traversal: %w", flag, migrate.ErrInvalidArgument)
	}
	return pinnedRepository{namespace: parts[1], repository: parts[2], commit: parts[3], dir: dir}, nil
}
