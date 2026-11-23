// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"regexp"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

var bitbucketSourceSpec = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9_-]*)/([A-Za-z0-9_.-]+)@([a-fA-F0-9]{40})(?::(.+))?$`)

func (g *globals) parseBitbucketSource(spec string) (*migrate.BitbucketSource, error) {
	parsed, err := parsePinnedRepository(spec, "--bitbucket-source", "WORKSPACE/REPO", bitbucketSourceSpec)
	if err != nil {
		return nil, err
	}
	token := ""
	if g.getenv != nil {
		token, _ = g.getenv("GOMIGRATE_BITBUCKET_TOKEN")
	}
	return &migrate.BitbucketSource{Workspace: parsed.namespace, Repository: parsed.repository, Commit: parsed.commit, Dir: parsed.dir, Token: token, Client: g.bitbucketClient}, nil
}
