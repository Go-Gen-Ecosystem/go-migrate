// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

var gitlabSourceSpec = regexp.MustCompile(`^([A-Za-z0-9_][A-Za-z0-9_.-]*(?:/[A-Za-z0-9_][A-Za-z0-9_.-]*)+)@([a-fA-F0-9]{40})(?::(.+))?$`)

func (g *globals) parseGitLabSource(spec string) (*migrate.GitLabSource, error) {
	parts := gitlabSourceSpec.FindStringSubmatch(spec)
	if parts == nil || !fs.ValidPath(parts[1]) {
		return nil, invalidGitLabSource()
	}
	dir := parts[3]
	if dir != "" && (!fs.ValidPath(dir) || strings.ContainsAny(dir, `\:`)) {
		return nil, invalidGitLabSource()
	}
	baseURL, token := "https://gitlab.com", ""
	if g.getenv != nil {
		if configured, _ := g.getenv("GOMIGRATE_GITLAB_URL"); configured != "" {
			baseURL = configured
		}
		token, _ = g.getenv("GOMIGRATE_GITLAB_TOKEN")
	}
	if baseURL != "" {
		u, err := url.Parse(baseURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
			return nil, fmt.Errorf("GOMIGRATE_GITLAB_URL requires an HTTPS instance base URL without credentials, query or fragment: %w", migrate.ErrInvalidArgument)
		}
	}
	return &migrate.GitLabSource{Project: parts[1], Commit: parts[2], Dir: dir, BaseURL: baseURL, Token: token, Client: g.gitlabClient}, nil
}

func invalidGitLabSource() error {
	return fmt.Errorf("--gitlab-source requires group[/subgroup]/project@<full-40-hex-commit>[:directory] with a relative directory and no URL or credentials: %w", migrate.ErrInvalidArgument)
}
