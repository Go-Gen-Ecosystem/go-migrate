// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"fmt"
	"regexp"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/firebird"
	"github.com/spf13/cobra"
)

// Receipt lookup is deliberately outside the MCP-facing nativeSession surface.
type nativeReceiptInspector interface {
	inspectReceipt(context.Context, string, *printer) error
}

var operatorPlanID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func newReceiptCmd(g *globals) *cobra.Command {
	var planID string
	cmd := &cobra.Command{
		Use: "receipt --plan-id ID", Short: "Inspect a native Firebird, rqlite or QL receipt; absence is inconclusive",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !operatorPlanID.MatchString(planID) {
				return fmt.Errorf("receipt requires the exact --plan-id from the reviewed native plan: %w", migrate.ErrInvalidArgument)
			}
			return g.withSession(cmd, func(ctx context.Context, s *session) error {
				inspector, ok := s.native.(nativeReceiptInspector)
				if !ok {
					return fmt.Errorf("receipt requires a native receipt driver: %w", migrate.ErrInvalidArgument)
				}
				return inspector.inspectReceipt(ctx, planID, newPrinter(cmd, g))
			})
		},
	}
	cmd.Flags().StringVar(&planID, "plan-id", "", "exact approved plan ID whose commit receipt should be inspected")
	_ = cmd.MarkFlagRequired("plan-id")
	return cmd
}

type firebirdReceiptJSON struct {
	Revision    int64  `json:"revision"`
	Direction   string `json:"direction"`
	Version     string `json:"version"`
	Checksum    string `json:"checksum"`
	Table       string `json:"table"`
	Incarnation string `json:"incarnation"`
	Shape       string `json:"shape"`
	PlanID      string `json:"plan_id"`
}

func describeFirebirdReceipt(r firebird.Receipt) firebirdReceiptJSON {
	return firebirdReceiptJSON{Revision: r.Revision, Direction: r.Direction.String(), Version: r.Version,
		Checksum: r.Checksum, Table: r.Table, Incarnation: r.Incarnation, Shape: r.Shape, PlanID: r.PlanID}
}

func (s *firebirdSession) inspectReceipt(ctx context.Context, planID string, p *printer) error {
	if s == nil || s.runner == nil || ctx == nil || p == nil || !operatorPlanID.MatchString(planID) {
		return migrate.ErrInvalidArgument
	}
	receipt, found, err := s.runner.Receipt(ctx, planID)
	if err != nil {
		return err
	}
	data := struct {
		Found   bool                 `json:"found"`
		Receipt *firebirdReceiptJSON `json:"receipt,omitempty"`
	}{Found: found}
	if found {
		row := describeFirebirdReceipt(receipt)
		data.Receipt = &row
	}
	p.emit(data, func() {
		if !found {
			p.printf("No Firebird receipt observed for this plan. A pending commit may still become visible; review before retrying.\n")
			return
		}
		p.printf("Firebird receipt confirmed: revision %d, %s %s, table %s.\n", receipt.Revision, receipt.Direction.String(), receipt.Version, receipt.Table)
	})
	return p.result(nil)
}
