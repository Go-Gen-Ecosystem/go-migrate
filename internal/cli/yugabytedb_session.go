// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/yugabytedb"
)

type yugabyteDBSession struct {
	*singleSchemaSession[yugabytedb.Plan]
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
	s := &yugabyteDBSession{singleSchemaSession: &singleSchemaSession[yugabytedb.Plan]{db: db, name: "YugabyteDB", project: projectYugabyteDBPlan}}
	s.runner, err = yugabytedb.NewRunner(db, schema, catalog)
	if err != nil {
		return nil, errors.Join(err, s.close())
	}
	s.singleSchemaSession.runner = s.runner
	return &session{native: s, cfg: cfg, dialect: config.YugabyteDBDriver}, nil
}

func projectYugabyteDBPlan(plan yugabytedb.Plan) singleSchemaStep {
	return singleSchemaStep{id: plan.ID, direction: plan.Direction, row: describeYugabyteDBPlan(plan), sql: plan.SQL}
}

func describeYugabyteDBPlan(plan yugabytedb.Plan) migrationJSON {
	return migrationJSON{Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum, NoTransaction: true}
}

func (s *yugabyteDBSession) resumeClaim(ctx context.Context, token string) error {
	if s == nil {
		return migrate.ErrInvalidArgument
	}
	return resumeSingleSchemaClaim(ctx, s.singleSchemaSession, token)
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
