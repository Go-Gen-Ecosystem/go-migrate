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
	return g.parseGitHubSourceFor(spec, "--github-source", "GOMIGRATE_GITHUB_TOKEN")
}

func (g *globals) parseGitHubEnterpriseSource(spec string) (*migrate.GitHubSource, error) {
	src, err := g.parseGitHubSourceFor(spec, "--github-enterprise-source", "GOMIGRATE_GHES_TOKEN")
	if err != nil {
		return nil, err
	}
	baseURL := ""
	if g.getenv != nil {
		baseURL, _ = g.getenv("GOMIGRATE_GHES_URL")
	}
	if baseURL == "" {
		return nil, fmt.Errorf("GOMIGRATE_GHES_URL is required for --github-enterprise-source: %w", migrate.ErrInvalidArgument)
	}
	src.EnterpriseURL = baseURL
	return src, nil
}

func (g *globals) parseGitHubSourceFor(spec, flag, tokenEnv string) (*migrate.GitHubSource, error) {
	parts := githubSourceSpec.FindStringSubmatch(spec)
	if parts == nil || parts[2] == "." || parts[2] == ".." {
		// Do not echo the supplied value: malformed URL credentials could contain a secret.
		return nil, fmt.Errorf("%s requires OWNER/REPO@<full-40-hex-commit>[:directory]: %w", flag, migrate.ErrInvalidArgument)
	}
	dir := parts[4]
	if dir != "" && (!fs.ValidPath(dir) || strings.ContainsAny(dir, `\:`)) {
		return nil, fmt.Errorf("%s directory must be a relative slash-separated path without traversal: %w", flag, migrate.ErrInvalidArgument)
	}
	token := ""
	if g.getenv != nil {
		token, _ = g.getenv(tokenEnv)
	}
	return &migrate.GitHubSource{Owner: parts[1], Repository: parts[2], Commit: parts[3], Dir: dir, Token: token, Client: g.githubClient}, nil
}

func (g *globals) requireWritableSource() error {
	if g.remoteSource() {
		return fmt.Errorf("remote sources are read-only; init, create and create_migration require a local directory: %w", migrate.ErrInvalidArgument)
	}
	return nil
}
