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

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/yugabytedb"
)

type yugabyteDBSession struct {
	db     *sql.DB
	runner *yugabytedb.Runner
}

var _ nativeSession = (*yugabyteDBSession)(nil)
var _ nativeClaimInspector = (*yugabyteDBSession)(nil)
var _ nativeTokenResumer = (*yugabyteDBSession)(nil)

func (g *globals) openYugabyteDB(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	controlOnly := operation == "bootstrap" || operation == "inspect-claim" || operation == "resume"
	if !controlOnly {
		switch operation {
		case "plan", "up", "down", "apply", "rollback", "status", "validate":
		default:
			return nil, fmt.Errorf("%s is unsupported for native YugabyteDB migrations: %w", operation, migrate.ErrInvalidArgument)
		}
	}
	if ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Database.Cluster != "" {
		return nil, fmt.Errorf("the YugabyteDB driver does not support a ClickHouse cluster selector: %w", migrate.ErrInvalidArgument)
	}
	var catalog *yugabytedb.Catalog
	var err error
	if !controlOnly {
		if err := g.pairedSQLSourceOptions(cfg, "YugabyteDB"); err != nil {
			return nil, err
		}
		catalog, err = yugabytedb.ParseCatalog(os.DirFS(cfg.Migrations.Dir))
		if err != nil {
			return nil, err
		}
	}
	db, schema, err := config.OpenYugabyteDB(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}
	s := &yugabyteDBSession{db: db}
	s.runner, err = yugabytedb.NewRunner(db, schema, catalog)
	if err != nil {
		return nil, errors.Join(err, s.close())
	}
	return &session{native: s, cfg: cfg, dialect: config.YugabyteDBDriver}, nil
}

func (s *yugabyteDBSession) ready(ctx context.Context) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return ctx.Err()
}

func (s *yugabyteDBSession) plan(ctx context.Context, req nativeRequest) (planJSON, error) {
	if err := validateSingleStepRequest("YugabyteDB", req); err != nil {
		return planJSON{}, err
	}
	if err := s.ready(ctx); err != nil {
		return planJSON{}, err
	}
	plan, err := s.runner.Plan(ctx, req.Direction)
	if err != nil {
		return planJSON{}, err
	}
	return singleSchemaPlan(plan.ID, plan.Direction, describeYugabyteDBPlan(plan), plan.SQL), nil
}

func (s *yugabyteDBSession) run(ctx context.Context, req nativeRequest, id string) (runJSON, error) {
	out := runJSON{Direction: req.Direction.String(), Applied: []migrationJSON{}}
	if err := validateSingleStepRequest("YugabyteDB", req); err != nil {
		return out, err
	}
	if err := s.ready(ctx); err != nil {
		return out, err
	}
	if strings.TrimSpace(id) == "" {
		return out, migrate.ErrInvalidArgument
	}
	plan, err := s.runner.Execute(ctx, req.Direction, id)
	if err != nil {
		return out, err
	}
	if plan.Version != "" {
		out.Applied = append(out.Applied, describeYugabyteDBPlan(plan))
	}
	return out, nil
}

func describeYugabyteDBPlan(plan yugabytedb.Plan) migrationJSON {
	return migrationJSON{Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum, NoTransaction: true}
}

func (s *yugabyteDBSession) status(ctx context.Context) (statusJSON, error) {
	if err := s.ready(ctx); err != nil {
		return statusJSON{}, err
	}
	status, err := s.runner.Status(ctx)
	if err != nil {
		return statusJSON{}, err
	}
	return newStatus(&status), nil
}

func (s *yugabyteDBSession) validate(ctx context.Context) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	return s.runner.Validate(ctx)
}

func (s *yugabyteDBSession) bootstrap(ctx context.Context) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	return s.runner.Initialize(ctx)
}

func (s *yugabyteDBSession) resumeClaim(ctx context.Context, token string) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	return s.runner.Resume(ctx, token)
}

type yugabyteDBClaimJSON struct {
	Token       string `json:"token"`
	PlanID      string `json:"plan_id"`
	Version     string `json:"version"`
	Table       string `json:"table"`
	SQL         string `json:"sql"`
	Marker      string `json:"marker"`
	Direction   string `json:"direction"`
	BeforeOID   uint32 `json:"before_oid"`
	ObservedOID uint32 `json:"observed_oid"`
	Observed    bool   `json:"observed"`
	Exists      bool   `json:"exists"`
	CanResume   bool   `json:"can_resume"`
}

func describeYugabyteDBClaim(c *yugabytedb.Claim) *yugabyteDBClaimJSON {
	if c == nil {
		return nil
	}
	return &yugabyteDBClaimJSON{Token: c.Token, PlanID: c.PlanID, Version: c.Version, Table: c.Table, SQL: c.SQL, Marker: c.Marker, Direction: c.Direction.String(), BeforeOID: c.BeforeOID, ObservedOID: c.ObservedOID, Observed: c.Observed, Exists: c.Exists, CanResume: c.CanResume}
}

func (s *yugabyteDBSession) inspectClaim(ctx context.Context, p *printer) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	if p == nil {
		return migrate.ErrInvalidArgument
	}
	claim, err := s.runner.InspectClaim(ctx)
	return emitYugabyteDBClaim(p, claim, err)
}

func emitYugabyteDBClaim(p *printer, claim *yugabytedb.Claim, err error) error {
	// Missing observations do not certify a clean journal. A known durable
	// claim is still useful evidence when physical inspection fails.
	if claim == nil && err != nil {
		return err
	}
	data := struct {
		Dirty bool                 `json:"dirty"`
		Claim *yugabyteDBClaimJSON `json:"claim,omitempty"`
	}{claim != nil, describeYugabyteDBClaim(claim)}
	return emitNativeClaim(p, data, func() {
		if claim == nil {
			p.printf("No unresolved YugabyteDB claim.\n")
			return
		}
		p.printf("%s  %s  token=%s\n", claim.Version, claim.Direction.String(), claim.Token)
		p.printf("  Table: %s | Before OID: %d | Observed OID: %d\n", claim.Table, claim.BeforeOID, claim.ObservedOID)
		p.printf("  Observed: %t | Exists: %t | Can resume: %t\n", claim.Observed, claim.Exists, claim.CanResume)
	}, err)
}

func (s *yugabyteDBSession) close() error {
	if s != nil && s.db != nil {
		if err := s.db.Close(); err != nil {
			return errors.New("disconnect from YugabyteDB failed")
		}
	}
	return nil
}
