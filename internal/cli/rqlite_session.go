// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"fmt"
	"os"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/rqlite"
)

type rqliteSession struct {
	*singleSchemaSession[rqlite.Plan]
	runner *rqlite.Runner
}

var _ nativeSession = (*rqliteSession)(nil)
var _ nativeReceiptInspector = (*rqliteSession)(nil)

func (g *globals) openRQLite(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	controlOnly := operation == "bootstrap" || operation == "receipt"
	if !controlOnly {
		switch operation {
		case "plan", "up", "down", "apply", "rollback", "status", "validate":
		default:
			return nil, fmt.Errorf("%s is unsupported for native rqlite migrations: %w", operation, migrate.ErrInvalidArgument)
		}
	}
	if ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Database.Cluster != "" {
		return nil, fmt.Errorf("rqlite does not support a ClickHouse cluster selector: %w", migrate.ErrInvalidArgument)
	}
	if !controlOnly {
		if err := g.pairedSQLSourceOptions(cfg, "rqlite"); err != nil {
			return nil, err
		}
	}
	// This only validates the endpoint and independently supplied target; it
	// performs no I/O. Diagnose a missing target before touching local sources.
	client, target, err := openRQLiteClient(cfg.Database, g.getenv)
	if err != nil {
		return nil, err
	}
	var catalog *rqlite.Catalog
	if !controlOnly {
		catalog, err = rqlite.ParseCatalog(os.DirFS(cfg.Migrations.Dir))
		if err != nil {
			return nil, err
		}
	}
	runner, err := rqlite.NewRunner(client, target, catalog, rqlite.RunnerOptions{MarkedOwnership: g.rqliteMarkedOwnership})
	if err != nil {
		return nil, err
	}
	s := &rqliteSession{runner: runner}
	s.singleSchemaSession = &singleSchemaSession[rqlite.Plan]{runner: runner, name: "rqlite", project: func(plan rqlite.Plan) singleSchemaStep {
		return projectRQLitePlan(plan, g.rqliteMarkedOwnership)
	}}
	return &session{native: s, cfg: cfg, dialect: config.RQLiteDriver}, nil
}

type rqliteBindingJSON struct {
	Endpoint          string `json:"endpoint"`
	DeploymentID      string `json:"deployment_id"`
	RestoreGeneration string `json:"restore_generation"`
	Instance          string `json:"instance"`
	BindingRevision   int64  `json:"binding_revision"`
}

type rqliteReviewTargetJSON struct {
	rqliteBindingJSON
	JournalEpoch    string `json:"journal_epoch"`
	JournalRevision int64  `json:"journal_revision"`
}

func describeRQLiteBinding(binding rqlite.Binding) rqliteBindingJSON {
	return rqliteBindingJSON{Endpoint: binding.Endpoint, DeploymentID: binding.Target.DeploymentID, RestoreGeneration: binding.Target.RestoreGeneration, Instance: binding.Instance, BindingRevision: binding.Revision}
}

func projectRQLitePlan(plan rqlite.Plan, marked bool) singleSchemaStep {
	mode, warning := "preserve", "Preserved authored tables cannot automatically roll back."
	if marked {
		mode, warning = "marked", "Marked rollback requires the exact stored definition and exclusive schema writers. Copied identical markers do not prove table or data identity."
	}
	row := migrationJSON{Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum}
	if plan.Version != "" {
		eligible := plan.AutomaticRollback
		row.AutomaticRollback = &eligible
	}
	target := &rqliteReviewTargetJSON{rqliteBindingJSON: describeRQLiteBinding(plan.Binding), JournalEpoch: plan.JournalEpoch, JournalRevision: plan.Revision}
	return singleSchemaStep{id: plan.ID, direction: plan.Direction, row: row, sql: plan.SQL, review: nativeReviewMetadata{Target: target, OwnershipMode: mode, Warning: warning}}
}

func (p *printer) rqliteTarget(target *rqliteReviewTargetJSON) {
	if target == nil {
		return
	}
	p.printRQLiteBinding(target.rqliteBindingJSON)
	p.printf("Journal epoch: %s | Journal revision: %d\n", target.JournalEpoch, target.JournalRevision)
}

func (s *rqliteSession) inspectReceipt(ctx context.Context, planID string, p *printer) error {
	if s == nil || s.runner == nil || ctx == nil || p == nil || !operatorPlanID.MatchString(planID) {
		return migrate.ErrInvalidArgument
	}
	receipt, err := s.runner.Receipt(ctx, planID)
	// The runtime deliberately joins this sentinel to read failures as well.
	// Only the standalone missing/scoped-out sentinel is an absent observation.
	if err != nil && err != rqlite.ErrReceiptUnavailable {
		return err
	}
	type receiptJSON struct {
		PlanID    string                 `json:"plan_id"`
		Version   string                 `json:"version"`
		Direction string                 `json:"direction"`
		Revision  int64                  `json:"revision"`
		Target    rqliteReviewTargetJSON `json:"target"`
	}
	data := struct {
		Found        bool         `json:"found"`
		Inconclusive bool         `json:"inconclusive"`
		PlanID       string       `json:"plan_id"`
		Warning      string       `json:"warning,omitempty"`
		Receipt      *receiptJSON `json:"receipt,omitempty"`
	}{Found: err == nil, Inconclusive: err != nil, PlanID: planID}
	if err == nil {
		data.Receipt = &receiptJSON{PlanID: receipt.PlanID, Version: receipt.Version, Direction: receipt.Direction.String(), Revision: receipt.Revision, Target: rqliteReviewTargetJSON{rqliteBindingJSON: describeRQLiteBinding(receipt.Binding), JournalEpoch: receipt.JournalEpoch, JournalRevision: receipt.Revision}}
	} else {
		data.Warning = "No receipt observed in the current binding. Absence does not establish rollback; inspect before retrying."
	}
	p.emit(data, func() {
		if data.Inconclusive {
			p.printf("%s\n", data.Warning)
			return
		}
		p.printf("rqlite receipt confirmed: revision %d, %s %s, plan %s.\n", receipt.Revision, receipt.Direction.String(), receipt.Version, receipt.PlanID)
		p.rqliteTarget(&data.Receipt.Target)
	})
	return p.result(nil)
}
