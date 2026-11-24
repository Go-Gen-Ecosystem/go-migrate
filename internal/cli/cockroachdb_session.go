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
	"github.com/go-gen-ecosystem/go-migrate/cockroachdb"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

type cockroachDBSession struct {
	db     *sql.DB
	runner *cockroachdb.Runner
}

var _ nativeSession = (*cockroachDBSession)(nil)
var _ nativeClaimInspector = (*cockroachDBSession)(nil)
var _ nativeTokenResumer = (*cockroachDBSession)(nil)
var _ nativeClaimCanceler = (*cockroachDBSession)(nil)

func (g *globals) openCockroachDB(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	controlOnly := nativeControlOperation(operation)
	if !controlOnly {
		switch operation {
		case "plan", "up", "down", "apply", "rollback", "status", "validate":
		default:
			return nil, fmt.Errorf("%s is unsupported for native CockroachDB migrations: %w", operation, migrate.ErrInvalidArgument)
		}
	}
	if ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Database.Cluster != "" {
		return nil, fmt.Errorf("the CockroachDB driver does not support a ClickHouse cluster selector: %w", migrate.ErrInvalidArgument)
	}
	var catalog *cockroachdb.Catalog
	var err error
	if !controlOnly {
		if err := g.pairedSQLSourceOptions(cfg, "CockroachDB"); err != nil {
			return nil, err
		}
		catalog, err = cockroachdb.ParseCatalog(os.DirFS(cfg.Migrations.Dir))
		if err != nil {
			return nil, err
		}
	}
	db, schema, err := config.OpenCockroachDB(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}
	s := &cockroachDBSession{db: db}
	s.runner, err = cockroachdb.NewRunner(db, schema, catalog)
	if err != nil {
		return nil, errors.Join(err, s.close())
	}
	return &session{native: s, cfg: cfg, dialect: config.CockroachDBDriver}, nil
}

func (s *cockroachDBSession) plan(ctx context.Context, req nativeRequest) (planJSON, error) {
	if err := validateSingleStepRequest("CockroachDB", req); err != nil {
		return planJSON{}, err
	}
	if s == nil || s.runner == nil || ctx == nil {
		return planJSON{}, migrate.ErrInvalidArgument
	}
	plan, err := s.runner.Plan(ctx, req.Direction)
	if err != nil {
		return planJSON{}, err
	}
	return singleSchemaPlan(plan.ID, plan.Direction, describeCockroachDBPlan(plan), plan.SQL), nil
}

func (s *cockroachDBSession) run(ctx context.Context, req nativeRequest, expectedID string) (runJSON, error) {
	out := runJSON{Direction: req.Direction.String(), Applied: []migrationJSON{}}
	if err := validateSingleStepRequest("CockroachDB", req); err != nil {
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
		out.Applied = append(out.Applied, describeCockroachDBPlan(plan))
	}
	return out, nil
}

func describeCockroachDBPlan(plan cockroachdb.Plan) migrationJSON {
	return migrationJSON{Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum}
}

func (s *cockroachDBSession) status(ctx context.Context) (statusJSON, error) {
	if s == nil || s.runner == nil || ctx == nil {
		return statusJSON{}, migrate.ErrInvalidArgument
	}
	status, err := s.runner.Status(ctx)
	if err != nil {
		return statusJSON{}, err
	}
	return newStatus(&status), nil
}

func (s *cockroachDBSession) validate(ctx context.Context) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.runner.Validate(ctx)
}

func (s *cockroachDBSession) bootstrap(ctx context.Context) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.runner.Initialize(ctx)
}

func (s *cockroachDBSession) resumeClaim(ctx context.Context, token string) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.runner.Resume(ctx, token)
}

func (s *cockroachDBSession) cancelClaim(ctx context.Context, token string) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.runner.CancelClaim(ctx, token)
}

type cockroachDBClaimJSON struct {
	Token       string `json:"token"`
	Phase       string `json:"phase"`
	Version     string `json:"version"`
	Table       string `json:"table"`
	SQL         string `json:"sql"`
	Direction   string `json:"direction"`
	BeforeOID   int64  `json:"before_oid"`
	AfterOID    int64  `json:"after_oid"`
	ObservedOID int64  `json:"observed_oid"`
	CanResume   bool   `json:"can_resume"`
	CanCancel   bool   `json:"can_cancel"`
}

func describeCockroachDBClaim(claim *cockroachdb.Claim) *cockroachDBClaimJSON {
	if claim == nil {
		return nil
	}
	return &cockroachDBClaimJSON{Token: claim.Token, Phase: claim.Phase, Version: claim.Version, Table: claim.Table, SQL: claim.SQL, Direction: claim.Direction.String(), BeforeOID: claim.BeforeOID, AfterOID: claim.AfterOID, ObservedOID: claim.ObservedOID, CanResume: claim.CanResume, CanCancel: claim.CanCancel}
}

func (s *cockroachDBSession) inspectClaim(ctx context.Context, p *printer) error {
	if s == nil || s.runner == nil || ctx == nil || p == nil {
		return migrate.ErrInvalidArgument
	}
	claim, err := s.runner.InspectClaim(ctx)
	if err != nil {
		return err
	}
	data := struct {
		Dirty bool                  `json:"dirty"`
		Claim *cockroachDBClaimJSON `json:"claim,omitempty"`
	}{claim != nil, describeCockroachDBClaim(claim)}
	p.emit(data, func() {
		if claim == nil {
			p.printf("No unresolved CockroachDB claim.\n")
			return
		}
		p.printf("%s  %s  phase=%s token=%s\n", claim.Version, claim.Direction.String(), claim.Phase, claim.Token)
		p.printf("  Table: %s | Before OID: %d | After OID: %d | Observed OID: %d\n", claim.Table, claim.BeforeOID, claim.AfterOID, claim.ObservedOID)
		p.printf("  Can resume: %t | Can cancel: %t\n", claim.CanResume, claim.CanCancel)
	})
	return p.result(nil)
}

func (s *cockroachDBSession) close() error {
	if s != nil && s.db != nil {
		if err := s.db.Close(); err != nil {
			return errors.New("disconnect from CockroachDB failed")
		}
	}
	return nil
}
