// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/spf13/cobra"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/mongodb"
)

// ExitLint is the exit code when lint findings reach the --fail-on level.
const ExitLint = 3

// ErrLintFailed is returned by lint when findings reach the --fail-on level.
var ErrLintFailed = errors.New("lint findings at or above the --fail-on level")

// severityRank orders severities; a threshold of 0 ("never") never fails.
var severityRank = map[string]int{"never": 0, "info": 1, "warning": 2, "error": 3}

// githubLevel maps severities to GitHub Actions annotation commands.
var githubLevel = map[string]string{"error": "error", "warning": "warning", "info": "notice"}

func newLintCmd(g *globals) *cobra.Command {
	var failOn string
	cmd := &cobra.Command{
		Use:   "lint",
		Short: "Analyze SQL risks or validate native MongoDB command files without a database",
		Long: "lint analyzes every SQL migration for the configured dialect without connecting to a database.\n" +
			"For mongodb it validates local native command catalogs only; it does not analyze command risks or execute commands.\n" +
			"Use -o github in GitHub Actions for inline PR annotations, or -o json for agents.\n" +
			"Suppress a rule in a file with: -- +migrate Lint ignore=<rule>[,<rule>]\n" +
			"Rules: " + strings.Join(migrate.LintRules(), ", "),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			threshold, ok := severityRank[failOn]
			if !ok {
				return fmt.Errorf("invalid --fail-on %q (error, warning, info, never)", failOn)
			}
			cfg, err := g.loadConfig(config.ForLint)
			if err != nil {
				return err
			}
			findings, err := g.lintMigrations(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			p := newPrinter(cmd, g)
			switch strings.ToLower(g.output) {
			case "github":
				p.json = false
				dir := cfg.Migrations.Dir
				if g.source != nil {
					dir = g.source.annotationBase
				}
				writeGitHub(p, dir, findings)
			case "text", "json":
				if isMongoDB(cfg.Database.Driver) {
					p.emit(newFindings(findings), func() { p.printf("MongoDB command catalog is valid (command validation only).\n") })
				} else {
					p.findings(findings)
				}
			default:
				return fmt.Errorf("invalid --output %q for lint (text, json, github)", g.output)
			}
			for _, f := range findings {
				if threshold > 0 && severityRank[f.Severity] >= threshold {
					return p.result(fmt.Errorf("%w: %s", ErrLintFailed, failOn))
				}
			}
			return p.result(nil)
		},
	}
	cmd.Flags().StringVar(&failOn, "fail-on", "error", "exit with code 3 when a finding has at least this severity: error | warning | info | never")
	return cmd
}

// writeGitHub prints GitHub Actions workflow commands, which render as
// inline annotations on the pull request's changed files.
func writeGitHub(p *printer, dir string, findings []migrate.Finding) {
	for _, f := range findings {
		file, _, _ := strings.Cut(f.Source, " | ") // first file of an up/down pair
		p.printf("::%s file=%s,title=%s::%s\n", githubLevel[f.Severity],
			ghProperty(path.Join(dir, file)), ghProperty("gomigrate "+f.Rule), ghData(f.Message+" Hint: "+f.Hint))
	}
}

// ghData and ghProperty escape values as GitHub's workflow command parser requires.
func ghData(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

func ghProperty(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C").Replace(s)
}

func (g *globals) lintMigrations(ctx context.Context, cfg config.Config) ([]migrate.Finding, error) {
	if isMongoDB(cfg.Database.Driver) {
		if g.remoteSource() {
			return nil, fmt.Errorf("MongoDB command validation requires a local directory; selected remote sources provide SQL only: %w", migrate.ErrInvalidArgument)
		}
		if len(cfg.Migrations.Contexts) != 0 || len(cfg.Migrations.Labels) != 0 || len(cfg.Migrations.Placeholders) != 0 {
			return nil, fmt.Errorf("MongoDB command validation does not support SQL contexts, labels or placeholders: %w", migrate.ErrInvalidArgument)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		_, err := mongodb.OpenCatalog(os.DirFS(cfg.Migrations.Dir))
		return nil, err
	}
	return migrate.Lint(cfg.Database.Driver, g.migrationSourceOptions(ctx, cfg.Migrations)...)
}

func isMongoDB(driver string) bool { return strings.EqualFold(driver, config.MongoDBDriver) }

func mongoCreateError() error {
	return fmt.Errorf("MongoDB command creation is not supported; create native command files manually and validate them with lint --driver mongodb: %w", migrate.ErrInvalidArgument)
}
