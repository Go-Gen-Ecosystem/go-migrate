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

func (g *globals) selectGCSSource(src migrate.GCSSource) {
	g.source = &selectedSource{
		option: func(ctx context.Context) migrate.Option { return migrate.WithGCSSource(ctx, src) },
	}
}

func (g *globals) selectGitLabSource(src migrate.GitLabSource) {
	g.source = &selectedSource{
		option:         func(ctx context.Context) migrate.Option { return migrate.WithGitLabSource(ctx, src) },
		annotationBase: src.Dir,
	}
}

func (g *globals) selectBitbucketSource(src migrate.BitbucketSource) {
	g.source = &selectedSource{
		option:         func(ctx context.Context) migrate.Option { return migrate.WithBitbucketSource(ctx, src) },
		annotationBase: src.Dir,
	}
}

func (g *globals) selectBitbucketDataCenterSource(src migrate.BitbucketDataCenterSource) {
	g.source = &selectedSource{
		option:         func(ctx context.Context) migrate.Option { return migrate.WithBitbucketDataCenterSource(ctx, src) },
		annotationBase: src.Dir,
	}
}

func selectParsedSource[T any](parse func(string) (*T, error), selectSource func(T)) func(string) error {
	return func(spec string) error {
		src, err := parse(spec)
		if err == nil {
			selectSource(*src)
		}
		return err
	}
}

func (g *globals) registerSourceFlags(root *cobra.Command) func(*cobra.Command, []string) error {
	type sourceFlag struct {
		name, usage, spec string
		selectSource      func(string) error
	}
	flags := []*sourceFlag{
		{name: "github-source", usage: "immutable GitHub SQL source OWNER/REPO@<full-40-hex-commit>[:directory]; token from GOMIGRATE_GITHUB_TOKEN", selectSource: selectParsedSource(g.parseGitHubSource, g.selectGitHubSource)},
		{name: "github-enterprise-source", usage: "immutable GitHub Enterprise Server SQL source OWNER/REPO@<full-40-hex-commit>[:directory]; requires GOMIGRATE_GHES_URL; token from GOMIGRATE_GHES_TOKEN", selectSource: selectParsedSource(g.parseGitHubEnterpriseSource, g.selectGitHubSource)},
		{name: "s3-source", usage: "immutable S3 SQL source s3://BUCKET/path/to/manifest.json#<64-hex-sha256>; credentials from the AWS credential chain", selectSource: selectParsedSource(g.parseS3Source, g.selectS3Source)},
		{name: "gcs-source", usage: "immutable Google Cloud Storage SQL source gs://BUCKET/path/to/manifest.json?generation=<positive-int64>#<64-hex-sha256>; credentials from Google ADC", selectSource: selectParsedSource(g.parseGCSSource, g.selectGCSSource)},
		{name: "gitlab-source", usage: "immutable GitLab SQL source group[/subgroup]/project@<full-40-hex-commit>[:directory]; instance and token from GOMIGRATE_GITLAB_URL and GOMIGRATE_GITLAB_TOKEN", selectSource: selectParsedSource(g.parseGitLabSource, g.selectGitLabSource)},
		{name: "bitbucket-source", usage: "immutable Bitbucket Cloud SQL source WORKSPACE/REPO@<full-40-hex-commit>[:directory]; OAuth bearer token from GOMIGRATE_BITBUCKET_TOKEN", selectSource: selectParsedSource(g.parseBitbucketSource, g.selectBitbucketSource)},
		{name: "bitbucket-dc-source", usage: "immutable Bitbucket Data Center SQL source PROJECT/REPO@<full-40-hex-commit>[:directory]; requires GOMIGRATE_BITBUCKET_DC_URL; bearer token from GOMIGRATE_BITBUCKET_DC_TOKEN", selectSource: selectParsedSource(g.parseBitbucketDataCenterSource, g.selectBitbucketDataCenterSource)},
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
