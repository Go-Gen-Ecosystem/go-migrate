// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"fmt"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/spf13/cobra"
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

func (g *globals) selectGitLabSource(src migrate.GitLabSource) {
	g.source = &selectedSource{
		option:         func(ctx context.Context) migrate.Option { return migrate.WithGitLabSource(ctx, src) },
		annotationBase: src.Dir,
	}
}

func (g *globals) registerSourceFlags(root *cobra.Command) func(*cobra.Command, []string) error {
	type sourceFlag struct {
		name, usage, spec string
		selectSource      func(string) error
	}
	flags := []*sourceFlag{
		{name: "github-source", usage: "immutable GitHub SQL source OWNER/REPO@<full-40-hex-commit>[:directory]; token from GOMIGRATE_GITHUB_TOKEN", selectSource: func(spec string) error {
			src, err := g.parseGitHubSource(spec)
			if err == nil {
				g.selectGitHubSource(*src)
			}
			return err
		}},
		{name: "s3-source", usage: "immutable S3 SQL source s3://BUCKET/path/to/manifest.json#<64-hex-sha256>; credentials from the AWS credential chain", selectSource: func(spec string) error {
			src, err := g.parseS3Source(spec)
			if err == nil {
				g.selectS3Source(*src)
			}
			return err
		}},
		{name: "gitlab-source", usage: "immutable GitLab SQL source group[/subgroup]/project@<full-40-hex-commit>[:directory]; instance and token from GOMIGRATE_GITLAB_URL and GOMIGRATE_GITLAB_TOKEN", selectSource: func(spec string) error {
			src, err := g.parseGitLabSource(spec)
			if err == nil {
				g.selectGitLabSource(*src)
			}
			return err
		}},
	}
	names := make([]string, 1, 1+len(flags))
	names[0] = "--dir"
	for _, flag := range flags {
		root.PersistentFlags().StringVar(&flag.spec, flag.name, "", flag.usage)
		names = append(names, "--"+flag.name)
	}
	return func(cmd *cobra.Command, _ []string) error {
		var selected *sourceFlag
		count := 0
		if root.PersistentFlags().Changed("dir") {
			count++
		}
		for _, flag := range flags {
			if root.PersistentFlags().Changed(flag.name) {
				count++
				selected = flag
			}
		}
		if count > 1 {
			return fmt.Errorf("%s are mutually exclusive: %w", strings.Join(names, ", "), migrate.ErrInvalidArgument)
		}
		if selected != nil {
			if err := selected.selectSource(selected.spec); err != nil {
				return err
			}
		}
		if cmd.Name() == "init" || cmd.Name() == "create" {
			return g.requireWritableSource()
		}
		return nil
	}
}

func (g *globals) remoteSource() bool { return g.source != nil }
