// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"github.com/spf13/cobra"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cratedb"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	risklint "github.com/go-gen-ecosystem/go-migrate/internal/lint"
	"github.com/go-gen-ecosystem/go-migrate/ql"
	"github.com/go-gen-ecosystem/go-migrate/rqlite"
)

// ExitLint is the exit code when lint findings reach the --fail-on level.
const ExitLint = 3

// ErrLintFailed is returned by lint when findings reach the --fail-on level.
var ErrLintFailed = errors.New("lint findings at or above the --fail-on level")

// severityRank orders severities; a threshold of 0 ("never") never fails.
var severityRank = map[string]int{"never": 0, "info": 1, "warning": 2, "error": 3}

// githubLevel maps severities to GitHub Actions annotation commands.
var githubLevel = map[string]string{"error": "error", "warning": "warning", "info": "notice"}

type nativeLintProfile struct {
	validate func(*globals, context.Context, config.Config) error
	message  string
}

func pairedTableLint[T any](name string, parse func(fs.FS) (*T, error)) nativeLintProfile {
	return nativeLintProfile{
		message: name + " table catalog is valid (offline structural validation only).",
		validate: func(g *globals, ctx context.Context, cfg config.Config) error {
			if err := g.pairedSQLSourceOptions(cfg, name); err != nil {
				return err
			}
			return validateLocalNativeCatalog(ctx, cfg.Migrations.Dir, func(fsys fs.FS) error {
				_, err := parse(fsys)
				return err
			})
		},
	}
}

// One registration selects both the structural validator and its factual text.
// SQL risk analysis continues through migrate.Lint for every other dialect.
var nativeLintProfiles = map[string]nativeLintProfile{
	config.CrateDBDriver: pairedTableLint("CrateDB", cratedb.ParseCatalog),
	config.RQLiteDriver:  pairedTableLint("rqlite", rqlite.ParseCatalog),
	config.QLDriver:      pairedTableLint("QL", ql.ParseCatalog),
	config.SpannerDriver: {validate: (*globals).validateSpannerCatalog, message: "Spanner GoogleSQL table catalog is valid (offline structural validation only)."},
	config.MongoDBDriver: {validate: func(g *globals, ctx context.Context, cfg config.Config) error {
		_, err := g.mongoCatalog(ctx, cfg.Migrations)
		return err
	}, message: "MongoDB command catalog is valid (command validation only)."},
	config.ClickHouseDriver:      {validate: (*globals).validateClickHouseCatalog, message: "ClickHouse distributed table DDL catalog is structurally valid."},
	config.ClickHouseCloudDriver: {validate: (*globals).validateClickHouseCatalog, message: "ClickHouse Cloud table DDL catalog is structurally valid (offline validation only)."},
	config.Neo4jDriver:           {validate: (*globals).validateNeo4jCatalog, message: "Neo4j schema catalog is valid (offline structural validation only)."},
	config.CassandraDriver:       {validate: (*globals).validateCQLCatalog, message: "Cassandra CQL catalog is valid (offline structural validation only)."},
	config.ScyllaDBDriver:        {validate: (*globals).validateCQLCatalog, message: "ScyllaDB CQL catalog is valid (offline structural validation only)."},
	config.CockroachDBDriver:     {validate: (*globals).validateCockroachDBCatalog, message: "CockroachDB table SQL catalog is valid (offline structural validation only)."},
	config.YugabyteDBDriver:      {validate: (*globals).validateYugabyteDBCatalog, message: "YugabyteDB YSQL table catalog is valid (offline structural validation only)."},
}

func newLintCmd(g *globals) *cobra.Command {
	var failOn string
	cmd := &cobra.Command{
		Use:   "lint",
		Short: "Analyze SQL risks or validate a native migration catalog offline",
		Long: "lint analyzes every SQL migration for the configured dialect without connecting to a database.\n" +
			"For cratedb and rqlite it validates local table catalogs offline. For redshift and firebird it analyzes SQL risks offline. Native execution uses paired table files.\n" +
			"For mongodb it validates local native command catalogs only; it does not analyze command risks or execute commands.\n" +
			"For clickhouse it validates the restricted local distributed table DDL catalog without server or completion checks.\n" +
			"For clickhouse-cloud it validates local Cloud table DDL only; online operations are unavailable.\n" +
			"For neo4j it validates local native schema Cypher files only, without connecting or checking online schema state.\n" +
			"For cassandra and scylladb it validates local CQL without connecting. Review the next migration with up --sql.\n" +
			"For cockroachdb it validates local paired table SQL only, without connecting or checking physical database state.\n" +
			"For yugabytedb it validates local paired YSQL tables only, without connecting or checking physical database state.\n" +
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
				if profile, ok := nativeLintProfiles[strings.ToLower(cfg.Database.Driver)]; ok {
					p.emit(newFindings(findings), func() { p.printf("%s\n", profile.message) })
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
	if profile, ok := nativeLintProfiles[strings.ToLower(cfg.Database.Driver)]; ok {
		return nil, profile.validate(g, ctx, cfg)
	}
	return migrate.Lint(cfg.Database.Driver, g.migrationSourceOptions(ctx, cfg.Migrations)...)
}

func isMongoDB(driver string) bool { return strings.EqualFold(driver, config.MongoDBDriver) }

// checkApply evaluates the canonical SQL captured in the approved native plan.
func nativeBlockingFindings(m risklint.Migration, source, version string) []migrate.Finding {
	var findings []migrate.Finding
	for _, issue := range risklint.Check(m) {
		if issue.Severity == risklint.Error {
			findings = append(findings, migrate.Finding{
				Rule: issue.Rule, Severity: string(issue.Severity), Message: issue.Message, Hint: issue.Hint,
				Version: version, Source: source, Statement: issue.Statement, SQL: issue.SQL,
			})
		}
	}
	return findings
}

func mongoCreateError() error {
	return fmt.Errorf("MongoDB command creation is not supported; create native command files manually and validate them with lint --driver mongodb: %w", migrate.ErrInvalidArgument)
}
