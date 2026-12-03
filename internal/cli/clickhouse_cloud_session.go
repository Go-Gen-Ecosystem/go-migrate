// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/clickhouse"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

type clickHouseCloudSession struct {
	*singleSchemaSession[clickhouse.CloudPlan]
	native *clickhouse.CloudRunner
}

var (
	_ nativeSession          = (*clickHouseCloudSession)(nil)
	_ nativeRecoverySession  = (*clickHouseCloudSession)(nil)
	_ nativeReceiptInspector = (*clickHouseCloudSession)(nil)
)

func (p *printer) cloudReview(review nativeReviewMetadata) {
	if b := review.CloudBinding; b != nil {
		p.printf("Cloud endpoint: %s | Operator service: %s | Database: %s | Database UUID: %s | Restore generation: %s\nWarning: %s\n", b.Target.Endpoint, b.Target.ServiceID, b.Target.Database, b.DatabaseUUID, b.Target.RestoreGeneration, review.Warning)
	}
}

func (g *globals) openClickHouseCloud(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	var files fs.FS
	switch operation {
	case "bootstrap", "inspect-claim", "resume", "receipt":
	case "plan", "up", "down", "apply", "rollback", "status", "validate":
		if err := g.clickHouseSourceOptions(cfg.Migrations); err != nil {
			return nil, err
		}
		files = os.DirFS(cfg.Migrations.Dir)
	default:
		return nil, fmt.Errorf("%s is unsupported for ClickHouse Cloud: %w", operation, migrate.ErrInvalidArgument)
	}
	db, target, err := config.OpenClickHouseCloud(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}
	runner, err := clickhouse.NewCloudRunner(db, target, files)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	s := &clickHouseCloudSession{singleSchemaSession: &singleSchemaSession[clickhouse.CloudPlan]{db: db, name: "ClickHouse Cloud", runner: runner, project: projectCloudPlan}, native: runner}
	return &session{native: s, cfg: cfg, dialect: config.ClickHouseCloudDriver}, nil
}

func projectCloudPlan(plan clickhouse.CloudPlan) singleSchemaStep {
	reversible := false
	row := describeClickHousePlan(plan.Plan)
	row.AutomaticRollback = &reversible
	return singleSchemaStep{id: plan.ID, direction: plan.Direction, row: row, sql: plan.SQL, review: nativeReviewMetadata{CloudBinding: &plan.Binding, Warning: "CREATE-only Cloud profile; rollback is unavailable. Service ID and restore generation are operator assertions."}}
}

func (s *clickHouseCloudSession) resume(ctx context.Context) error { return s.native.Resume(ctx) }

func (s *clickHouseCloudSession) inspectClaim(ctx context.Context, p *printer) error {
	claim, err := s.native.InspectClaim(ctx)
	if err != nil && claim == nil {
		return err
	}
	data := struct {
		Dirty bool                   `json:"dirty"`
		Claim *clickhouse.CloudClaim `json:"claim,omitempty"`
	}{claim != nil, claim}
	return emitNativeClaim(p, data, func() {
		if claim == nil {
			p.printf("No unresolved ClickHouse Cloud claim.\n")
		} else {
			p.printf("Pending Cloud claim %s; positive recovery evidence available: %t.\n", claim.PlanID, claim.CanResume)
		}
	}, err)
}

func (s *clickHouseCloudSession) inspectReceipt(ctx context.Context, id string, p *printer) error {
	if !operatorPlanID.MatchString(id) || p == nil {
		return migrate.ErrInvalidArgument
	}
	receipt, err := s.native.Receipt(ctx, id)
	if err != nil && !errors.Is(err, clickhouse.ErrCloudReceiptMissing) {
		return err
	}
	type receiptJSON struct {
		clickhouse.CloudReceipt
		Direction string `json:"direction"`
	}
	result := struct {
		PlanID       string       `json:"plan_id"`
		Found        bool         `json:"found"`
		Inconclusive bool         `json:"inconclusive"`
		Receipt      *receiptJSON `json:"receipt,omitempty"`
	}{PlanID: id, Found: err == nil, Inconclusive: err != nil}
	if err == nil {
		result.Receipt = &receiptJSON{CloudReceipt: receipt, Direction: receipt.Direction.String()}
	}
	p.emit(result, func() {
		if result.Found {
			p.printf("Cloud completion confirmed at revision %d.\n", receipt.Revision)
		} else {
			p.printf("No positive receipt observed; outcome remains inconclusive.\n")
		}
	})
	return p.result(nil)
}
