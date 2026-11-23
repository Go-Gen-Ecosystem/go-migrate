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
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/spanner"
)

type spannerSession struct {
	cleanup func()
	runner  *spanner.Runner
}

var _ nativeSession = (*spannerSession)(nil)
var _ nativeRecoverySession = (*spannerSession)(nil)

func (g *globals) openSpanner(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	controlOnly := operation == "bootstrap" || operation == "inspect-claim" || operation == "resume"
	if !controlOnly {
		switch operation {
		case "plan", "up", "down", "apply", "rollback", "status", "validate":
		default:
			return nil, fmt.Errorf("%s is unsupported for native Spanner migrations: %w", operation, migrate.ErrInvalidArgument)
		}
	}
	if ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Database.Cluster != "" {
		return nil, fmt.Errorf("the Spanner driver does not support a ClickHouse cluster selector: %w", migrate.ErrInvalidArgument)
	}
	var catalog *spanner.Catalog
	var err error
	if !controlOnly {
		if err := g.spannerSourceOptions(cfg); err != nil {
			return nil, err
		}
		catalog, err = spanner.ParseCatalogWithMode(os.DirFS(cfg.Migrations.Dir), g.spannerMode())
		if err != nil {
			return nil, err
		}
	}
	service, database, cleanup, err := config.OpenSpanner(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}
	s := &spannerSession{cleanup: cleanup}
	s.runner, err = spanner.NewRunner(service, database, catalog)
	if err != nil {
		return nil, errors.Join(err, s.close())
	}
	return &session{native: s, cfg: cfg, dialect: config.SpannerDriver}, nil
}

func (s *spannerSession) plan(ctx context.Context, req nativeRequest) (planJSON, error) {
	if err := validateSingleStepRequest("Spanner", req); err != nil {
		return planJSON{}, err
	}
	if s == nil || s.runner == nil || ctx == nil {
		return planJSON{}, migrate.ErrInvalidArgument
	}
	plan, err := s.runner.Plan(ctx, req.Direction)
	if err != nil {
		return planJSON{}, err
	}
	return describeSpannerPreview(plan), nil
}

func (s *spannerSession) run(ctx context.Context, req nativeRequest, expectedID string) (runJSON, error) {
	out := runJSON{Direction: req.Direction.String(), Applied: []migrationJSON{}}
	if err := validateSingleStepRequest("Spanner", req); err != nil {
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
		out.Applied = append(out.Applied, describeSpannerPlan(plan))
	}
	return out, nil
}

func describeSpannerPlan(plan spanner.Plan) migrationJSON {
	return migrationJSON{Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum, NoTransaction: true}
}

func (s *spannerSession) status(ctx context.Context) (statusJSON, error) {
	if s == nil || s.runner == nil || ctx == nil {
		return statusJSON{}, migrate.ErrInvalidArgument
	}
	status, err := s.runner.Status(ctx)
	if err != nil {
		return statusJSON{}, err
	}
	out := newStatus(&status)
	for i := range out.Migrations {
		reversible := status.Migrations[i].Reversible
		out.Migrations[i].AutomaticRollback = &reversible
	}
	return out, nil
}

func (s *spannerSession) validate(ctx context.Context) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.runner.Validate(ctx)
}

func (s *spannerSession) bootstrap(ctx context.Context) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.runner.Initialize(ctx)
}

func describeSpannerPreview(plan spanner.Plan) planJSON {
	out := singleSchemaPlan(plan.ID, plan.Direction, describeSpannerPlan(plan), plan.SQL)
	if plan.Version != "" {
		out.OwnershipMode = string(plan.Mode)
		out.Warning = plan.Warning
	}
	return out
}

func (s *spannerSession) close() error {
	if s != nil && s.cleanup != nil {
		s.cleanup()
	}
	return nil
}

func (s *spannerSession) resume(ctx context.Context) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.runner.Resume(ctx)
}

type spannerClaimJSON struct {
	PlanID        string                `json:"plan_id"`
	OperationID   string                `json:"operation_id"`
	Version       string                `json:"version"`
	Table         string                `json:"table"`
	SQL           string                `json:"sql"`
	Direction     string                `json:"direction"`
	OwnershipMode spanner.OwnershipMode `json:"ownership_mode"`
	Warning       string                `json:"warning"`
	CommitTimes   []time.Time           `json:"commit_times,omitempty"`
	State         spanner.DDLState      `json:"state"`
}

func (s *spannerSession) inspectClaim(ctx context.Context, p *printer) error {
	if s == nil || s.runner == nil || ctx == nil || p == nil {
		return migrate.ErrInvalidArgument
	}
	claim, err := s.runner.InspectClaim(ctx)
	return emitSpannerClaim(p, claim, err)
}

func emitSpannerClaim(p *printer, claim *spanner.ClaimStatus, err error) error {
	if err != nil && claim == nil {
		return err
	}
	var view *spannerClaimJSON
	if claim != nil {
		view = &spannerClaimJSON{PlanID: claim.PlanID, OperationID: claim.OperationID, Version: claim.Version, Table: claim.Table, SQL: claim.SQL, Direction: claim.Direction.String(), OwnershipMode: claim.Mode, Warning: claim.Warning, State: claim.State, CommitTimes: claim.CommitTimes}
	}
	data := struct {
		Dirty bool              `json:"dirty"`
		Claim *spannerClaimJSON `json:"claim,omitempty"`
	}{claim != nil, view}
	return emitNativeClaim(p, data, func() {
		if view == nil {
			p.printf("No unresolved Spanner claim.\n")
			return
		}
		p.printf("Spanner claim %s: %s (plan %s).\n%s\nUse resume only after the named operation and table evidence confirm completion.\n", view.OperationID, view.State, view.PlanID, view.SQL)
		if view.Warning != "" {
			p.printf("%s\n", view.Warning)
		}
	}, err)
}

func isSpanner(driver string) bool { return strings.EqualFold(driver, config.SpannerDriver) }
func spannerCreateError() error {
	return fmt.Errorf("native Spanner scaffolding is unavailable; author version_description.up.sql with one GoogleSQL CREATE TABLE and trailing PRIMARY KEY, optional matching .down.sql DROP TABLE, then run lint --driver spanner: %w", migrate.ErrInvalidArgument)
}
func (g *globals) spannerMode() spanner.OwnershipMode {
	if g.preserveDDL {
		return spanner.PreserveDDL
	}
	return spanner.Marked
}
func (g *globals) spannerSourceOptions(cfg config.Config) error {
	if g.hasSQLSourceOptions(cfg.Migrations) || cfg.Database.Cluster != "" {
		return fmt.Errorf("native Spanner requires local paired GoogleSQL files without SQL source options, history overrides, lock settings, filters, baseline or cluster selectors: %w", migrate.ErrInvalidArgument)
	}
	return nil
}
func (g *globals) validateSpannerCatalog(ctx context.Context, cfg config.Config) error {
	if err := g.spannerSourceOptions(cfg); err != nil {
		return err
	}
	return validateLocalNativeCatalog(ctx, cfg.Migrations.Dir, func(fsys fs.FS) error { _, err := spanner.ParseCatalogWithMode(fsys, g.spannerMode()); return err })
}
