// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/clickhouse"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

type clickHouseSession struct {
	runner  *clickhouse.Runner
	journal *clickhouse.Journal
	db      *sql.DB
}

var _ nativeSession = (*clickHouseSession)(nil)

func (g *globals) openClickHouse(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	controlOnly := false
	switch operation {
	case "bootstrap", "inspect-claim", "resume":
		controlOnly = true
	case "plan", "up", "down", "apply", "rollback", "status", "validate":
	default:
		return nil, fmt.Errorf("%s is unsupported for native ClickHouse migrations: %w", operation, migrate.ErrInvalidArgument)
	}
	if ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Database.Cluster == "" || cfg.Database.MaxOpenConns < 0 {
		return nil, fmt.Errorf("ClickHouse requires an explicit cluster and a nonnegative pool size: %w", migrate.ErrInvalidArgument)
	}
	if !controlOnly {
		if err := g.clickHouseSourceOptions(cfg.Migrations); err != nil {
			return nil, err
		}
	}
	opts, err := clickHouseOptions(cfg.Database)
	if err != nil {
		return nil, err
	}
	if opts.Auth.Database == "" {
		return nil, fmt.Errorf("select an explicit ClickHouse database in the URI path or database.name: %w", migrate.ErrInvalidArgument)
	}
	if opts.Protocol != chdriver.Native || opts.DialTimeout < 0 || opts.ReadTimeout < 0 || opts.MaxOpenConns < 0 || opts.MaxIdleConns < 0 {
		return nil, fmt.Errorf("ClickHouse requires the native protocol and nonnegative connection limits: %w", migrate.ErrInvalidArgument)
	}
	poolSize := cfg.Database.MaxOpenConns
	if poolSize == 0 {
		poolSize = opts.MaxOpenConns
	}
	if poolSize == 0 {
		poolSize = 1
	}
	db := chdriver.OpenDB(opts)
	db.SetMaxOpenConns(poolSize)
	db.SetMaxIdleConns(poolSize)
	s := &clickHouseSession{db: db}
	path := "/gomigrate/" + cfg.Database.Cluster + "/" + opts.Auth.Database + "/history"
	if controlOnly {
		s.journal, err = clickhouse.NewJournal(db, opts.Auth.Database, cfg.Database.Cluster, path)
	} else {
		s.runner, err = clickhouse.NewRunner(db, opts.Auth.Database, cfg.Database.Cluster, path, os.DirFS(cfg.Migrations.Dir))
	}
	if err != nil {
		return nil, errors.Join(err, s.close())
	}
	return &session{native: s, cfg: cfg, dialect: config.ClickHouseDriver}, nil
}

func (g *globals) clickHouseSourceOptions(m config.Migrations) error {
	if g.hasSQLSourceOptions(m) {
		return fmt.Errorf("ClickHouse catalogs require local versioned DDL without SQL source options, table overrides, lock settings, filters or baseline options: %w", migrate.ErrInvalidArgument)
	}
	return nil
}

func (g *globals) validateClickHouseCatalog(ctx context.Context, cfg config.Config) error {
	if err := g.clickHouseSourceOptions(cfg.Migrations); err != nil {
		return err
	}
	if ctx == nil {
		return migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if isClickHouseCloud(cfg.Database.Driver) {
		if cfg.Database.Cluster != "" {
			return fmt.Errorf("ClickHouse Cloud catalogs do not support a cluster selector: %w", migrate.ErrInvalidArgument)
		}
		return clickhouse.ValidateCloudCatalog(os.DirFS(cfg.Migrations.Dir), cfg.Database.Name)
	}
	return clickhouse.ValidateCatalog(os.DirFS(cfg.Migrations.Dir), cfg.Database.Name, cfg.Database.Cluster)
}

func validateClickHouseRequest(req nativeRequest) error {
	return validateSingleStepRequest("ClickHouse", req)
}

func (s *clickHouseSession) plan(ctx context.Context, req nativeRequest) (planJSON, error) {
	if err := validateClickHouseRequest(req); err != nil {
		return planJSON{}, err
	}
	if s == nil || s.runner == nil || ctx == nil {
		return planJSON{}, migrate.ErrInvalidArgument
	}
	plan, err := s.runner.Plan(ctx, req.Direction)
	if err != nil {
		return planJSON{}, err
	}
	return singleSchemaPlan(plan.ID, plan.Direction, describeClickHousePlan(plan), plan.SQL), nil
}

func (s *clickHouseSession) run(ctx context.Context, req nativeRequest, expectedID string) (runJSON, error) {
	out := runJSON{Direction: req.Direction.String(), Applied: []migrationJSON{}}
	if err := validateClickHouseRequest(req); err != nil {
		return out, err
	}
	if s == nil || s.runner == nil || ctx == nil || strings.TrimSpace(expectedID) == "" {
		return out, migrate.ErrInvalidArgument
	}
	plan, err := s.runner.Execute(ctx, req.Direction, expectedID)
	if err != nil {
		return out, err
	}
	if plan.Version != "" {
		out.Applied = append(out.Applied, describeClickHousePlan(plan))
	}
	return out, nil
}

func describeClickHousePlan(plan clickhouse.Plan) migrationJSON {
	return migrationJSON{Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum, NoTransaction: true}
}

func (s *clickHouseSession) status(ctx context.Context) (statusJSON, error) {
	if s == nil || s.runner == nil || ctx == nil {
		return statusJSON{}, migrate.ErrInvalidArgument
	}
	status, err := s.runner.Status(ctx)
	if err != nil {
		return statusJSON{}, err
	}
	return newStatus(&status), nil
}

func (s *clickHouseSession) validate(ctx context.Context) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	_, err := s.runner.Plan(ctx, migrate.Up)
	return err
}

func (s *clickHouseSession) bootstrap(ctx context.Context) error {
	if s == nil || s.journal == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.journal.Initialize(ctx)
}

func (s *clickHouseSession) resume(ctx context.Context) error {
	if s == nil || s.journal == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.journal.Resume(ctx)
}

func (s *clickHouseSession) inspectClaim(ctx context.Context, p *printer) error {
	if s == nil || s.journal == nil || ctx == nil || p == nil {
		return migrate.ErrInvalidArgument
	}
	claim, err := s.journal.InspectClaim(ctx)
	if err != nil && claim == nil {
		return err
	}
	data := struct {
		Dirty bool                    `json:"dirty"`
		Claim *clickhouse.ClaimStatus `json:"claim,omitempty"`
	}{claim != nil, claim}
	render := func() {
		if claim == nil {
			p.printf("No unresolved ClickHouse claim.\n")
			return
		}
		p.printf("%s  %s  %s  %s\n", claim.Version, claim.Direction, claim.Token, claim.DDL.State)
		for _, h := range claim.DDL.Hosts {
			p.printf("  %s:%d  %s\n", h.Target.Host, h.Target.NativePort, h.Status)
		}
	}
	return emitNativeClaim(p, data, render, err)
}

func (s *clickHouseSession) close() error {
	if s == nil || s.db == nil {
		return nil
	}
	if err := s.db.Close(); err != nil {
		return errors.New("ClickHouse disconnect failed")
	}
	return nil
}

func isClickHouse(driver string) bool { return strings.EqualFold(driver, config.ClickHouseDriver) }

func isClickHouseCloud(driver string) bool {
	return strings.EqualFold(driver, config.ClickHouseCloudDriver)
}

func clickHouseCloudUnavailable() error {
	return fmt.Errorf("ClickHouse Cloud database sessions are unavailable; use lint for offline catalog validation: %w", migrate.ErrInvalidArgument)
}
