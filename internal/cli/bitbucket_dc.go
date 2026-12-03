// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"fmt"
	"regexp"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

var bitbucketDCSourceSpec = regexp.MustCompile(`^(~?[A-Za-z0-9][A-Za-z0-9_.-]*)/([A-Za-z0-9_.-]+)@([a-fA-F0-9]{40})(?::(.+))?$`)

func (g *globals) parseBitbucketDataCenterSource(spec string) (*migrate.BitbucketDataCenterSource, error) {
	parsed, err := parsePinnedRepository(spec, "--bitbucket-dc-source", "PROJECT/REPO", bitbucketDCSourceSpec)
	if err != nil {
		return nil, err
	}
	baseURL, token := "", ""
	if g.getenv != nil {
		baseURL, _ = g.getenv("GOMIGRATE_BITBUCKET_DC_URL")
		token, _ = g.getenv("GOMIGRATE_BITBUCKET_DC_TOKEN")
	}
	if baseURL == "" {
		return nil, fmt.Errorf("GOMIGRATE_BITBUCKET_DC_URL is required for --bitbucket-dc-source: %w", migrate.ErrInvalidArgument)
	}
	return &migrate.BitbucketDataCenterSource{BaseURL: baseURL, Project: parsed.namespace, Repository: parsed.repository, Commit: parsed.commit, Dir: parsed.dir, Token: token, Client: g.bitbucketClient}, nil
}
