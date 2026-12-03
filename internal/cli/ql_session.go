// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"fmt"
	"os"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/ql"
)

type qlSession struct {
	*singleSchemaSession[ql.Plan]
	runner *ql.Runner
}

var _ nativeSession = (*qlSession)(nil)
var _ nativeReceiptInspector = (*qlSession)(nil)

func (g *globals) openQL(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	if ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	controlOnly := operation == "bootstrap" || operation == "receipt"
	if !controlOnly {
		switch operation {
		case "plan", "up", "down", "apply", "rollback", "status", "validate":
		default:
			return nil, fmt.Errorf("%s is unsupported for native QL migrations: %w", operation, migrate.ErrInvalidArgument)
		}
	}
	filename, err := config.QLFilename(cfg.Database)
	if err != nil {
		return nil, err
	}
	var catalog *ql.Catalog
	if !controlOnly {
		if err := g.pairedSQLSourceOptions(cfg, "QL"); err != nil {
			return nil, err
		}
		catalog, err = ql.ParseCatalog(os.DirFS(cfg.Migrations.Dir))
		if err != nil {
			return nil, err
		}
	}
	timeout := cfg.Database.ConnectTimeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	startup, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	open := ql.OpenExisting
	if operation == "bootstrap" {
		open = ql.Open
	}
	runner, err := open(startup, filename, catalog)
	if err != nil {
		return nil, err
	}
	s := &qlSession{runner: runner}
	s.singleSchemaSession = &singleSchemaSession[ql.Plan]{runner: runner, name: "QL", project: func(plan ql.Plan) singleSchemaStep {
		row := migrationJSON{Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum}
		eligible := plan.Reversible
		if plan.Version != "" {
			row.AutomaticRollback = &eligible
		}
		return singleSchemaStep{id: plan.ID, direction: plan.Direction, row: row, sql: plan.SQL, review: nativeReviewMetadata{OwnershipMode: "marked", Warning: "QL records a creation-specific ownership index. Automatic rollback requires the exact definition and marker; copied private metadata or file replacement/restoration do not prove physical identity."}}
	}}
	return &session{native: s, cfg: cfg, dialect: config.QLDriver}, nil
}

func (s *qlSession) close() error {
	if s == nil || s.runner == nil {
		return nil
	}
	return s.runner.Close()
}

func (s *qlSession) inspectReceipt(ctx context.Context, id string, p *printer) error {
	if s == nil || s.runner == nil || ctx == nil || p == nil || !operatorPlanID.MatchString(id) {
		return migrate.ErrInvalidArgument
	}
	receipt, found, err := s.runner.Receipt(ctx, id)
	if err != nil {
		return err
	}
	type receiptJSON struct {
		PlanID    string `json:"plan_id"`
		Version   string `json:"version"`
		Direction string `json:"direction"`
		Revision  int64  `json:"revision"`
		Target    string `json:"target"`
		Instance  string `json:"instance"`
		Marker    string `json:"marker"`
		Shape     string `json:"shape"`
	}
	data := struct {
		Found        bool         `json:"found"`
		Inconclusive bool         `json:"inconclusive"`
		PlanID       string       `json:"plan_id"`
		Receipt      *receiptJSON `json:"receipt,omitempty"`
	}{Found: found, Inconclusive: !found, PlanID: id}
	if found {
		data.Receipt = &receiptJSON{PlanID: receipt.PlanID, Version: receipt.Version, Direction: receipt.Direction.String(), Revision: receipt.Revision, Target: receipt.Target, Instance: receipt.Instance, Marker: receipt.Marker, Shape: receipt.Shape}
	}
	p.emit(data, func() {
		if !found {
			p.printf("No QL receipt observed for this plan. Absence does not establish rollback; inspect before retrying.\n")
			return
		}
		p.printf("QL receipt confirmed: revision %d, %s %s, plan %s.\n", receipt.Revision, receipt.Direction.String(), receipt.Version, receipt.PlanID)
	})
	return p.result(nil)
}
