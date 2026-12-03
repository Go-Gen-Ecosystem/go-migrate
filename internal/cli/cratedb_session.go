// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cratedb"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

type crateDBSession struct {
	*singleSchemaSession[cratedb.Plan]
	runner *cratedb.Runner
}

var _ nativeSession = (*crateDBSession)(nil)
var _ nativeClaimInspector = (*crateDBSession)(nil)
var _ nativeTokenResumer = (*crateDBSession)(nil)

func (g *globals) openCrateDB(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	controlOnly := operation == "bootstrap" || operation == "inspect-claim" || operation == "resume"
	if !controlOnly {
		switch operation {
		case "plan", "up", "down", "apply", "rollback", "status", "validate":
		default:
			return nil, fmt.Errorf("%s is unsupported for native CrateDB migrations: %w", operation, migrate.ErrInvalidArgument)
		}
	}
	if ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Database.Cluster != "" {
		return nil, fmt.Errorf("the CrateDB driver does not support a ClickHouse cluster selector: %w", migrate.ErrInvalidArgument)
	}
	var catalog *cratedb.Catalog
	var err error
	if !controlOnly {
		if err := g.pairedSQLSourceOptions(cfg, "CrateDB"); err != nil {
			return nil, err
		}
		catalog, err = cratedb.ParseCatalog(os.DirFS(cfg.Migrations.Dir))
		if err != nil {
			return nil, err
		}
	}
	db, schema, err := config.OpenCrateDB(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}
	s := &crateDBSession{singleSchemaSession: &singleSchemaSession[cratedb.Plan]{db: db, name: "CrateDB", project: projectCrateDBPlan}}
	s.runner, err = cratedb.NewRunner(db, schema, catalog)
	if err != nil {
		return nil, errors.Join(err, s.close())
	}
	s.singleSchemaSession.runner = s.runner
	return &session{native: s, cfg: cfg, dialect: config.CrateDBDriver}, nil
}

func projectCrateDBPlan(plan cratedb.Plan) singleSchemaStep {
	return singleSchemaStep{id: plan.ID, direction: plan.Direction, row: describeCrateDBPlan(plan), sql: plan.SQL}
}

func describeCrateDBPlan(plan cratedb.Plan) migrationJSON {
	return migrationJSON{Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum, NoTransaction: true}
}

func (s *crateDBSession) resumeClaim(ctx context.Context, token string) error {
	if s == nil {
		return migrate.ErrInvalidArgument
	}
	return resumeSingleSchemaClaim(ctx, s.singleSchemaSession, token)
}

type crateDBClaimJSON struct {
	Token             string                     `json:"token"`
	PlanID            string                     `json:"plan_id"`
	Version           string                     `json:"version"`
	Table             string                     `json:"table"`
	SQL               string                     `json:"sql"`
	Marker            string                     `json:"marker"`
	Direction         string                     `json:"direction"`
	BeforeStorageID   cratedb.StoragePartitionID `json:"before_storage_id"`
	ObservedStorageID cratedb.StoragePartitionID `json:"observed_storage_id"`
	Observed          bool                       `json:"observed"`
	Exists            bool                       `json:"exists"`
	CanResume         bool                       `json:"can_resume"`
}

func describeCrateDBClaim(c *cratedb.Claim) *crateDBClaimJSON {
	if c == nil {
		return nil
	}
	return &crateDBClaimJSON{Token: c.Token, PlanID: c.PlanID, Version: c.Version, Table: c.Table, SQL: c.SQL, Marker: c.Marker, Direction: c.Direction.String(), BeforeStorageID: c.BeforeStorageID, ObservedStorageID: c.ObservedStorageID, Observed: c.Observed, Exists: c.Exists, CanResume: c.CanResume}
}

func (s *crateDBSession) inspectClaim(ctx context.Context, p *printer) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	if p == nil {
		return migrate.ErrInvalidArgument
	}
	claim, err := s.runner.InspectClaim(ctx)
	return emitCrateDBClaim(p, claim, err)
}

func emitCrateDBClaim(p *printer, claim *cratedb.Claim, err error) error {
	// A durable claim remains useful evidence even when physical inspection
	// fails. An absent observation must never certify a clean journal.
	if claim == nil && err != nil {
		return err
	}
	data := struct {
		Dirty bool              `json:"dirty"`
		Claim *crateDBClaimJSON `json:"claim,omitempty"`
	}{claim != nil, describeCrateDBClaim(claim)}
	return emitNativeClaim(p, data, func() {
		if claim == nil {
			p.printf("No unresolved CrateDB claim.\n")
			return
		}
		p.printf("%s  %s  token=%s\n", claim.Version, claim.Direction.String(), claim.Token)
		p.printf("  Table: %s | Before storage ID: %s | Observed storage ID: %s\n", claim.Table, claim.BeforeStorageID, claim.ObservedStorageID)
		p.printf("  Observed: %t | Exists: %t | Can resume: %t\n", claim.Observed, claim.Exists, claim.CanResume)
	}, err)
}
