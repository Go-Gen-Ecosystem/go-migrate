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
	risklint "github.com/go-gen-ecosystem/go-migrate/internal/lint"
	"github.com/go-gen-ecosystem/go-migrate/internal/script"
	"github.com/go-gen-ecosystem/go-migrate/redshift"
)

type redshiftSession struct {
	*singleSchemaSession[redshift.Plan]
	native *redshift.Runner
}

func (g *globals) openRedshift(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	if ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, _, err := config.ParseRedshiftTarget(cfg.Database); err != nil {
		return nil, err
	}
	var catalog *redshift.Catalog
	switch operation {
	case "bootstrap", "receipt":
		// An operator can inspect a receipt after losing the original catalog.
	case "plan", "up", "down", "apply", "rollback", "status", "validate":
		if err := g.pairedSQLSourceOptions(cfg, "Redshift"); err != nil {
			return nil, err
		}
		parsed, err := redshift.ParseCatalog(os.DirFS(cfg.Migrations.Dir))
		if err != nil {
			return nil, err
		}
		catalog = parsed
	default:
		return nil, fmt.Errorf("%s is unsupported for native Redshift migrations: %w", operation, migrate.ErrInvalidArgument)
	}
	db, target, err := config.OpenRedshift(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}
	runner, err := redshift.NewRunner(db, target, catalog)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	s := &redshiftSession{singleSchemaSession: &singleSchemaSession[redshift.Plan]{db: db, name: "Redshift", runner: runner, project: projectRedshiftPlan}, native: runner}
	return &session{native: s, cfg: cfg, dialect: config.RedshiftDriver}, nil
}

func projectRedshiftPlan(plan redshift.Plan) singleSchemaStep {
	row := migrationJSON{Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum}
	if plan.Version != "" {
		eligible := plan.Reversible
		row.AutomaticRollback = &eligible
		row.Statements = []string{plan.DDL}
		if plan.MetadataSQL != "" {
			row.Statements = append(row.Statements, plan.MetadataSQL)
		}
	}
	return singleSchemaStep{id: plan.ID, direction: plan.Direction, row: row, review: nativeReviewMetadata{RedshiftBinding: &plan.Binding}}
}

func (s *redshiftSession) checkApply(ctx context.Context, req nativeRequest, expected string) ([]migrate.Finding, error) {
	if req.Direction != migrate.Up {
		return nil, migrate.ErrInvalidArgument
	}
	projected, err := s.plan(ctx, req)
	if err != nil {
		return nil, nativeGrantError(err)
	}
	if projected.PlanID != expected {
		return nil, migrate.ErrPlanChanged
	}
	if len(projected.Migrations) == 0 {
		return nil, nil
	}
	row := projected.Migrations[0]
	input := risklint.Migration{Dialect: config.RedshiftDriver, Up: row.Statements, Versioned: true, Reversible: row.AutomaticRollback != nil && *row.AutomaticRollback, Lexical: script.Lexical{DollarQuotes: true}}
	return nativeBlockingFindings(input, row.Source, row.Version), nil
}

func (s *redshiftSession) inspectReceipt(ctx context.Context, id string, p *printer) error {
	if !operatorPlanID.MatchString(id) || p == nil {
		return migrate.ErrInvalidArgument
	}
	receipt, found, err := s.native.Receipt(ctx, id)
	if err != nil {
		return err
	}
	type receiptJSON struct {
		redshift.Receipt
		Direction string `json:"direction"`
	}
	result := struct {
		PlanID       string       `json:"plan_id"`
		Found        bool         `json:"found"`
		Inconclusive bool         `json:"inconclusive"`
		Receipt      *receiptJSON `json:"receipt,omitempty"`
	}{PlanID: id, Found: found, Inconclusive: !found}
	if found {
		result.Receipt = &receiptJSON{Receipt: receipt, Direction: receipt.Direction.String()}
	}
	p.emit(result, func() {
		if found {
			p.printf("Redshift commit confirmed at revision %d for %s %s.\n", receipt.Revision, receipt.Direction.String(), receipt.Version)
		} else {
			p.printf("No receipt observed for this plan. The commit outcome remains unknown.\n")
		}
	})
	return p.result(nil)
}
