// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// selectedSource holds the provider-independent behavior used by every command.
// A nil source selects the configured local directory.
type selectedSource struct {
	option         func(context.Context) migrate.Option
	annotationBase string
}

func (g *globals) selectGitHubSource(src migrate.GitHubSource) {
	g.source = &selectedSource{
		option:         func(ctx context.Context) migrate.Option { return migrate.WithGitHubSource(ctx, src) },
		annotationBase: src.Dir,
	}
}

func (g *globals) selectS3Source(src migrate.S3Source) {
	g.source = &selectedSource{
		option: func(ctx context.Context) migrate.Option { return migrate.WithS3Source(ctx, src) },
	}
}

func (g *globals) remoteSource() bool { return g.source != nil }
