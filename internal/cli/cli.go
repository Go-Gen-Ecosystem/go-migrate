// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package cli implements the gomigrate command line.
//
// Every command has two renderings of the same result: human text (default)
// and a JSON envelope (--output json) with a stable schema and stable error
// codes, so CI pipelines and AI agents act on structure, never on prose.
// Progress logs go to stderr through halolog in both modes.
package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/go-gen-ecosystem/halolog"
	jsonfmt "github.com/go-gen-ecosystem/halolog/adapters/formatters/json"
	textfmt "github.com/go-gen-ecosystem/halolog/adapters/formatters/text"
	"github.com/go-gen-ecosystem/halolog/adapters/outputs/console"
	"github.com/go-gen-ecosystem/halolog/core"
	"github.com/go-gen-ecosystem/halolog/types"
	"github.com/spf13/cobra"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

// Exit codes.
const (
	ExitOK      = 0
	ExitError   = 1
	ExitPending = 2 // status --fail-on-pending found pending migrations
)

// ErrPending is returned by `status --fail-on-pending` when migrations are pending.
var ErrPending = errors.New("pending migrations")

// errNoMigrationsDir: the configured migrations directory does not exist.
var errNoMigrationsDir = errors.New("migrations directory not found (run `gomigrate init` or pass --dir)")

// globals holds the persistent flags shared by every command.
type globals struct {
	preserveDDL              bool
	preserveDDLSet           bool
	rqliteMarkedOwnership    bool
	rqliteMarkedOwnershipSet bool
	configPath               string
	source                   *selectedSource
	githubClient             *http.Client
	gitlabClient             *http.Client
	gcsClient                *http.Client
	bitbucketClient          *http.Client
	s3Client                 migrate.S3ObjectReader
	overrides                config.Overrides
	logLevel                 string
	logFormat                string
	output                   string
	stderr                   io.Writer
	getenv                   func(string) (string, bool)
}

func (g *globals) json() bool { return strings.EqualFold(g.output, "json") }

// Run executes gomigrate with args and returns the process exit code. In JSON
// mode errors are reported as a JSON envelope on stdout as well.
func Run(ctx context.Context, version string, args []string, stdout, stderr io.Writer, getenv func(string) (string, bool)) int {
	root, g := newRoot(version, stdout, stderr, getenv)
	root.SetArgs(args)
	cmd, err := root.ExecuteContextC(ctx)
	if err == nil {
		return ExitOK
	}
	// Gate outcomes (pending migrations, lint findings) have already printed
	// their result document; they only set the exit code.
	gate := map[error]int{ErrPending: ExitPending, ErrLintFailed: ExitLint}
	for sentinel, code := range gate {
		if errors.Is(err, sentinel) {
			if !g.json() {
				_, _ = fmt.Fprintln(stderr, "Error:", err)
			}
			return code
		}
	}
	if g.json() {
		writeErrorJSON(stdout, cmd.Name(), err)
	} else {
		_, _ = fmt.Fprintln(stderr, "Error:", err)
	}
	return ExitError
}

// newRoot builds the command tree with its environment passed in, so tests
// need no global state.
func newRoot(version string, stdout, stderr io.Writer, getenv func(string) (string, bool)) (*cobra.Command, *globals) {
	g := &globals{stderr: stderr, getenv: getenv}
	root := &cobra.Command{
		Use:           "gomigrate",
		Short:         "Versioned SQL and native database migrations",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	sourcePreRun := g.registerSourceFlags(root)
	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		g.preserveDDLSet = root.PersistentFlags().Changed("preserve-ddl")
		g.rqliteMarkedOwnershipSet = root.PersistentFlags().Changed("rqlite-marked-ownership")
		if g.preserveDDLSet {
			switch cmd.Name() {
			case "up", "lint", "validate", "status", "mcp":
			default:
				return fmt.Errorf("--preserve-ddl selects Spanner CREATE policy and is unsupported for %s: %w", cmd.Name(), migrate.ErrInvalidArgument)
			}
		}
		if g.rqliteMarkedOwnershipSet && cmd.Name() == "init" {
			return fmt.Errorf("--rqlite-marked-ownership selects online runtime ownership; init only writes a starter config: %w", migrate.ErrInvalidArgument)
		}
		return sourcePreRun(cmd, args)
	}
	root.SetOut(stdout)
	root.SetErr(stderr)
	pf := root.PersistentFlags()
	pf.StringVarP(&g.configPath, "config", "c", "", "config file (default "+config.DefaultPath+")")
	pf.StringVar(&g.overrides.DSN, "dsn", "", "database DSN or URL (prefer GOMIGRATE_DSN: command lines are visible to other processes)")
	pf.StringVar(&g.overrides.Driver, "driver", "", "postgres | mysql | sqlite | sqlite3-cgo (CGO builds) | sqlcipher (CGO + SQLCipher library build; operator GOMIGRATE_SQLCIPHER_KEY) | ql (native QL file format 1 only) | sqlserver | oracle | db2 | mongodb | clickhouse | clickhouse-cloud | neo4j | cassandra | scylladb | cockroachdb | yugabytedb | cratedb | rqlite | redshift (transactional table migrations) | firebird | spanner")
	pf.BoolVar(&g.preserveDDL, "preserve-ddl", false, "Spanner CREATE only: preserve original DDL without ownership marker; that installation can never automatically roll back")
	pf.BoolVar(&g.rqliteMarkedOwnership, "rqlite-marked-ownership", false, "rqlite only: opt into marked CREATE and guarded automatic DROP; default preserves authored tables; MCP clients cannot change this startup policy")
	pf.StringVar(&g.overrides.Cluster, "cluster", "", "self-managed ClickHouse cluster from system.clusters")
	pf.StringVar(&g.overrides.Dir, "dir", "", "migrations directory")
	pf.StringVar(&g.overrides.Table, "table", "", "history table (name or schema.name)")
	pf.StringSliceVar(&g.overrides.Contexts, "context", nil, "active contexts for Context-targeted migrations (repeatable)")
	pf.StringSliceVar(&g.overrides.Labels, "label", nil, "active labels for Labels-targeted migrations (repeatable)")
	pf.StringToStringVar(&g.overrides.Placeholders, "placeholder", nil, "placeholder value name=value for ${name} in SQL (repeatable)")
	pf.StringVar(&g.overrides.BaselineOnMigrate, "baseline-on-migrate", "", "baseline an existing, untracked schema at this version before up")
	pf.StringVarP(&g.output, "output", "o", "text", "text | json (stable schema for CI and agents); lint also accepts github")
	pf.StringVar(&g.logLevel, "log-level", "info", "debug | info | warn | error")
	pf.StringVar(&g.logFormat, "log-format", "text", "text | json (logs go to stderr)")

	root.AddCommand(
		newInitCmd(g), newCreateCmd(g), newUpCmd(g), newDownCmd(g), newRedoCmd(g),
		newStatusCmd(g), newValidateCmd(g), newRepairCmd(g), newMarkAppliedCmd(g),
		newBaselineCmd(g), newTagCmd(g), newLintCmd(g), newMCPCmd(g, version), newBootstrapCmd(g), newInspectDDLCmd(g),
		newNativeClaimCmd(g, false), newNativeClaimCmd(g, true), newCancelClaimCmd(g), newReceiptCmd(g), newRQLiteTargetCmd(g), newRedshiftRebindCmd(g),
	)
	return root, g
}

// session is an opened database plus a Migrator for one command.
type session struct {
	db      *sql.DB
	m       *migrate.Migrator
	native  nativeSession
	cfg     config.Config
	dialect string
}

func (s *session) Close() error {
	if s.native != nil {
		return s.native.close()
	}
	return s.db.Close()
}

func (g *globals) loadConfig(use config.Use) (config.Config, error) {
	path, explicit := g.configPath, g.configPath != ""
	if !explicit {
		path = config.DefaultPath
	}
	overrides := g.overrides
	if g.remoteSource() {
		// A local directory is irrelevant to a selected remote source, including its environment expansion.
		overrides.Dir = "."
	}
	cfg, err := config.Load(path, explicit, overrides, g.getenv, use)
	if err == nil && (g.preserveDDLSet || g.preserveDDL) && !isSpanner(cfg.Database.Driver) {
		return config.Config{}, fmt.Errorf("--preserve-ddl requires the native Spanner driver: %w", migrate.ErrInvalidArgument)
	}
	if err == nil && (g.rqliteMarkedOwnershipSet || g.rqliteMarkedOwnership) && !strings.EqualFold(cfg.Database.Driver, config.RQLiteDriver) {
		return config.Config{}, fmt.Errorf("--rqlite-marked-ownership requires the native rqlite driver: %w", migrate.ErrInvalidArgument)
	}
	return cfg, err
}

func (g *globals) open(ctx context.Context, operation string) (*session, error) {
	if out := strings.ToLower(g.output); out != "text" && out != "json" {
		return nil, fmt.Errorf("invalid --output %q (text, json)", g.output)
	}
	use := config.ForConnection
	if nativeControlOperation(operation) {
		use = config.ForDatabase
	}
	cfg, err := g.loadConfig(use)
	if err != nil {
		return nil, err
	}
	if operation == "bootstrap" && isMongoDB(cfg.Database.Driver) {
		// MongoDB bootstrap keeps its existing catalog and option validation.
		// Other native journal controls require only database state.
		cfg, err = g.loadConfig(config.ForConnection)
		if err != nil {
			return nil, err
		}
	}
	if operation == "receipt" {
		switch strings.ToLower(cfg.Database.Driver) {
		case config.FirebirdDriver, config.RQLiteDriver, config.QLDriver, config.RedshiftDriver, config.ClickHouseCloudDriver:
		default:
			return nil, fmt.Errorf("receipt requires the native Firebird, Redshift, rqlite, QL or ClickHouse Cloud driver: %w", migrate.ErrInvalidArgument)
		}
	}
	switch strings.ToLower(cfg.Database.Driver) {
	case config.MongoDBDriver:
		return g.openMongo(ctx, cfg, operation)
	case config.ClickHouseDriver:
		return g.openClickHouse(ctx, cfg, operation)
	case config.ClickHouseCloudDriver:
		return g.openClickHouseCloud(ctx, cfg, operation)
	case config.Neo4jDriver:
		return g.openNeo4j(ctx, cfg, operation)
	case config.CassandraDriver, config.ScyllaDBDriver:
		return g.openCQL(ctx, cfg, operation)
	case config.CockroachDBDriver:
		return g.openCockroachDB(ctx, cfg, operation)
	case config.YugabyteDBDriver:
		return g.openYugabyteDB(ctx, cfg, operation)
	case config.CrateDBDriver:
		return g.openCrateDB(ctx, cfg, operation)
	case config.RQLiteDriver:
		return g.openRQLite(ctx, cfg, operation)
	case config.QLDriver:
		return g.openQL(ctx, cfg, operation)
	case config.FirebirdDriver:
		return g.openFirebird(ctx, cfg, operation)
	case config.RedshiftDriver:
		return g.openRedshift(ctx, cfg, operation)
	case config.SpannerDriver:
		return g.openSpanner(ctx, cfg, operation)
	}
	if nativeControlOperation(operation) {
		return nil, fmt.Errorf("%s requires a supported native driver: %w", operation, migrate.ErrInvalidArgument)
	}
	if !g.remoteSource() {
		if st, err := os.Stat(cfg.Migrations.Dir); err != nil || !st.IsDir() {
			return nil, fmt.Errorf("%q: %w", cfg.Migrations.Dir, errNoMigrationsDir)
		}
	}
	db, dialectName, endpoint, err := config.OpenWithEndpoint(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}
	logger, err := g.logger()
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	opts := append(g.migratorOptions(ctx, cfg, logger), migrate.WithApprovalEndpoint(endpoint))
	m, err := migrate.New(db, dialectName, opts...)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &session{db: db, m: m, cfg: cfg, dialect: dialectName}, nil
}

func (g *globals) migratorOptions(ctx context.Context, cfg config.Config, logger halolog.Logger) []migrate.Option {
	mc := cfg.Migrations
	opts := g.migrationSourceOptions(ctx, mc)
	opts = append(opts,
		migrate.WithLogger(logger),
		migrate.WithAllowOutOfOrder(mc.AllowOutOfOrder),
		migrate.WithAllowMissing(mc.AllowMissing),
	)
	if mc.LockTimeout > 0 {
		opts = append(opts, migrate.WithLockWait(mc.LockTimeout))
	}
	if mc.BaselineOnMigrate != "" {
		opts = append(opts, migrate.WithBaselineOnMigrate(mc.BaselineOnMigrate))
	}
	return opts
}

func (g *globals) migrationSourceOptions(ctx context.Context, mc config.Migrations) []migrate.Option {
	opts := []migrate.Option{}
	if g.source != nil {
		opts = append(opts, g.source.option(ctx))
	} else {
		opts = append(opts, migrate.WithFS(os.DirFS(mc.Dir)))
	}
	opts = append(opts,
		migrate.WithContexts(mc.Contexts...),
		migrate.WithLabels(mc.Labels...),
	)
	if mc.Table != "" {
		opts = append(opts, migrate.WithTable(mc.Table)) // also sets the ${migrate:table} placeholder
	}
	if mc.Placeholders != nil {
		opts = append(opts, migrate.WithPlaceholders(mc.Placeholders))
	}
	return opts
}

func (g *globals) logger() (halolog.Logger, error) {
	levels := map[string]types.LogLevel{
		"debug": types.DebugLevel, "info": types.InfoLevel, "warn": types.WarnLevel, "error": types.ErrorLevel,
	}
	lvl, ok := levels[strings.ToLower(g.logLevel)]
	if !ok {
		return nil, fmt.Errorf("invalid --log-level %q (debug, info, warn, error)", g.logLevel)
	}
	var formatter types.Formatter
	switch strings.ToLower(g.logFormat) {
	case "text":
		formatter = textfmt.NewTextFormatter()
	case "json":
		formatter = jsonfmt.NewJsonFormatter()
	default:
		return nil, fmt.Errorf("invalid --log-format %q (text, json)", g.logFormat)
	}
	return core.New().Component("gomigrate").Level(lvl).Adapter(console.NewWithWriter(g.stderr, formatter)).Build()
}

// withSession runs fn with a session for a cobra command.
func (g *globals) withSession(cmd *cobra.Command, fn func(context.Context, *session) error) error {
	return g.sessionFor(cmd.Context(), cmd.Name(), fn)
}

// sessionFor opens the database for one supported operation.
func (g *globals) sessionFor(ctx context.Context, operation string, fn func(context.Context, *session) error) (err error) {
	s, err := g.open(ctx, operation)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := s.Close(); err == nil && cerr != nil {
			err = cerr
		}
	}()
	return fn(ctx, s)
}
