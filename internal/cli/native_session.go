// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/clickhouse"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

type nativeRequest struct {
	Direction migrate.Direction
	Target    string
	Steps     int
}

// Native backends supply their own validation and execution semantics while the
// CLI and MCP share target-bound approval and result handling.
type nativeSession interface {
	plan(context.Context, nativeRequest) (planJSON, error)
	run(context.Context, nativeRequest, string) (runJSON, error)
	status(context.Context) (statusJSON, error)
	validate(context.Context) error
	bootstrap(context.Context) error
	close() error
}

// Optional SQL risk policy for native backends that retain broad SQL lint.
type nativeApplyChecker interface {
	checkApply(context.Context, nativeRequest, string) ([]migrate.Finding, error)
}

func (g *globals) hasSQLSourceOptions(m config.Migrations) bool {
	return g.remoteSource() || m.Table != "" || m.LockTimeout != 0 || m.AllowMissing || m.AllowOutOfOrder || m.BaselineOnMigrate != "" || len(m.Contexts) != 0 || len(m.Labels) != 0 || len(m.Placeholders) != 0
}

func (g *globals) pairedSQLSourceOptions(cfg config.Config, name string) error {
	if g.hasSQLSourceOptions(cfg.Migrations) || cfg.Database.Cluster != "" {
		return fmt.Errorf("native %s requires local paired SQL files without SQL source options, history overrides, lock settings, filters, baseline or cluster selectors: %w", name, migrate.ErrInvalidArgument)
	}
	return nil
}

func validateLocalNativeCatalog(ctx context.Context, dir string, validate func(fs.FS) error) error {
	if ctx == nil || validate == nil {
		return migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return validate(os.DirFS(dir))
}

type nativeProfile struct {
	name            string
	sqlPreview      bool
	previewLanguage string
}

var nativeProfiles = map[string]nativeProfile{
	config.SpannerDriver:         {name: "Spanner", sqlPreview: true, previewLanguage: "GoogleSQL"},
	config.MongoDBDriver:         {name: "MongoDB"},
	config.ClickHouseDriver:      {name: "ClickHouse", sqlPreview: true},
	config.Neo4jDriver:           {name: "Neo4j", sqlPreview: true, previewLanguage: "Cypher"},
	config.CassandraDriver:       {name: "Cassandra", sqlPreview: true, previewLanguage: "CQL"},
	config.ScyllaDBDriver:        {name: "ScyllaDB", sqlPreview: true, previewLanguage: "CQL"},
	config.CockroachDBDriver:     {name: "CockroachDB", sqlPreview: true, previewLanguage: "SQL"},
	config.YugabyteDBDriver:      {name: "YugabyteDB", sqlPreview: true, previewLanguage: "YSQL"},
	config.CrateDBDriver:         {name: "CrateDB", sqlPreview: true, previewLanguage: "SQL"},
	config.RQLiteDriver:          {name: "rqlite", sqlPreview: true, previewLanguage: "SQLite SQL"},
	config.FirebirdDriver:        {name: "Firebird", sqlPreview: true, previewLanguage: "SQL"},
	config.ClickHouseCloudDriver: {name: "ClickHouse Cloud", sqlPreview: true, previewLanguage: "SQL"},
	config.RedshiftDriver:        {name: "Redshift", sqlPreview: true, previewLanguage: "SQL"},
	config.QLDriver:              {name: "QL", sqlPreview: true, previewLanguage: "table SQL"},
}

func nativeProfileFor(driver string) (nativeProfile, bool) {
	profile, ok := nativeProfiles[strings.ToLower(driver)]
	return profile, ok
}

func nativeCreateError(driver string) error {
	switch strings.ToLower(driver) {
	case config.CrateDBDriver, config.RQLiteDriver, config.QLDriver, config.RedshiftDriver:
		return fmt.Errorf("author a version_description.up.sql CREATE TABLE and optional matching .down.sql DROP TABLE, then run lint --driver %s: %w", strings.ToLower(driver), migrate.ErrInvalidArgument)
	}
	if isYugabyteDB(driver) {
		return yugabyteDBCreateError()
	}
	if isSpanner(driver) {
		return spannerCreateError()
	}
	if isFirebird(driver) {
		return firebirdCreateError()
	}
	if isCockroachDB(driver) {
		return cockroachDBCreateError()
	}
	if err := cqlCreateError(driver); err != nil {
		return err
	}
	if isNeo4j(driver) {
		return neo4jCreateError()
	}
	profile, ok := nativeProfileFor(driver)
	if !ok {
		return nil
	}
	if !profile.sqlPreview {
		return mongoCreateError()
	}
	return nil
}

func nativeDownRequest(driver string, target migrate.DownTarget) (nativeRequest, error) {
	if target.Tag != "" {
		profile, _ := nativeProfileFor(driver)
		return nativeRequest{}, fmt.Errorf("%s native catalogs do not support SQL tags: %w", profile.name, migrate.ErrInvalidArgument)
	}
	return nativeRequest{Direction: migrate.Down, Target: target.To, Steps: target.Steps}, nil
}

func nativePreviewOrRun(ctx context.Context, s *session, request nativeRequest, confirmed bool, planID string) (any, error) {
	if !confirmed {
		plan, err := s.native.plan(ctx, request)
		if err != nil {
			return nil, err
		}
		return plan, errConfirmationRequired
	}
	result, err := s.native.run(ctx, request, planID)
	return nativeRunData(result, err), nativeGrantError(err)
}

// An unresolved native write carries no applied list: an empty list could imply
// that no effects committed or no durable ClickHouse claim needs recovery.
func nativeRunData(data runJSON, err error) any {
	if errors.Is(err, migrate.ErrCommitOutcomeUnknown) || errors.Is(err, migrate.ErrDirty) || errors.Is(err, clickhouse.ErrJournalWriteUnknown) || errors.Is(err, clickhouse.ErrCloudUnresolved) {
		return nil
	}
	return data
}

func nativeGrantError(err error) error {
	if errors.Is(err, migrate.ErrApprovalTarget) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(migrate.ErrPlanChanged, err)
	}
	return err
}

func nativeControlOperation(operation string) bool {
	switch operation {
	case "bootstrap", "inspect-claim", "resume", "cancel-claim", "receipt":
		return true
	default:
		return false
	}
}

func validateSingleStepRequest(name string, req nativeRequest) error {
	if req.Direction != migrate.Up && req.Direction != migrate.Down || req.Target != "" || req.Steps < 0 || req.Steps > 1 || req.Direction == migrate.Up && req.Steps != 0 {
		return fmt.Errorf("%s executes one next version or one rollback step; target and multi-step selectors are unsupported: %w", name, migrate.ErrInvalidArgument)
	}
	return nil
}

func singleSchemaPlan(id string, direction migrate.Direction, row migrationJSON, statement string) planJSON {
	out := planJSON{DryRun: true, Direction: direction.String(), PlanID: id, Migrations: []migrationJSON{}}
	if row.Version != "" {
		if len(row.Statements) == 0 {
			row.Statements = []string{statement}
		}
		out.Migrations = append(out.Migrations, row)
	}
	return out
}
