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

var githubSourceSpec = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9-]*)/([A-Za-z0-9_.-]+)@([a-fA-F0-9]{40})(?::(.+))?$`)

func (g *globals) parseGitHubSource(spec string) (*migrate.GitHubSource, error) {
	parts := githubSourceSpec.FindStringSubmatch(spec)
	if parts == nil || parts[2] == "." || parts[2] == ".." {
		// Do not echo the supplied value: malformed URL credentials could contain a secret.
		return nil, fmt.Errorf("--github-source requires OWNER/REPO@<full-40-hex-commit>[:directory]: %w", migrate.ErrInvalidArgument)
	}
	dir := parts[4]
	if dir != "" && (!fs.ValidPath(dir) || strings.ContainsAny(dir, `\:`)) {
		return nil, fmt.Errorf("--github-source directory must be a relative slash-separated path without traversal: %w", migrate.ErrInvalidArgument)
	}
	token := ""
	if g.getenv != nil {
		token, _ = g.getenv("GOMIGRATE_GITHUB_TOKEN")
	}
	return &migrate.GitHubSource{Owner: parts[1], Repository: parts[2], Commit: parts[3], Dir: dir, Token: token, Client: g.githubClient}, nil
}

func (g *globals) requireWritableSource() error {
	if g.remoteSource() {
		return fmt.Errorf("remote sources (--github-source, --s3-source) are read-only; init, create and create_migration require a local directory: %w", migrate.ErrInvalidArgument)
	}
	return nil
}
