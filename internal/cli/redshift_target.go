// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"errors"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/redshift"
	"github.com/spf13/cobra"
)

// Rebinding must be performed with ordinary deployment traffic drained and the
// old writer fenced. It is an operator action and has no MCP tool equivalent.
func newRedshiftRebindCmd(g *globals) *cobra.Command {
	var previous, approved string
	cmd := &cobra.Command{
		Use:   "redshift-rebind --from-generation OLD",
		Short: "Review or apply a Redshift restore generation change",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) (runErr error) {
			apply := cmd.Flags().Changed("expect-plan")
			if !g.json() && !strings.EqualFold(g.output, "text") || previous == "" || apply && !operatorPlanID.MatchString(approved) {
				return migrate.ErrInvalidArgument
			}
			cfg, err := g.loadConfig(config.ForDatabase)
			if err != nil {
				return err
			}
			next, _, err := config.ParseRedshiftTarget(cfg.Database)
			if err != nil {
				return err
			}
			old := next
			old.RestoreGeneration = previous
			if old == next || old.Validate() != nil {
				return migrate.ErrInvalidArgument
			}
			ctx := cmd.Context()
			db, _, err := config.OpenRedshift(ctx, cfg.Database)
			if err != nil {
				return err
			}
			defer func() { runErr = errors.Join(runErr, db.Close()) }()
			runner, err := redshift.NewRunner(db, old, nil)
			if err != nil {
				return err
			}
			binding, err := runner.InspectBinding(ctx)
			if err != nil {
				return err
			}
			id := redshiftRebindID(binding, next)
			p := newPrinter(cmd, g)
			if apply {
				if approved != id {
					return migrate.ErrPlanChanged
				}
				binding, err = runner.Rebind(ctx, binding, next)
				if err != nil {
					return err
				}
				p.emit(binding, func() {
					p.printf("Restore generation %s bound at revision %d.\n", binding.Target.RestoreGeneration, binding.Revision)
				})
				return p.result(nil)
			}
			result := struct {
				PlanID        string           `json:"plan_id"`
				Current       redshift.Binding `json:"current"`
				NewGeneration string           `json:"new_generation"`
			}{id, binding, next.RestoreGeneration}
			p.emit(result, func() {
				p.printf("Namespace %s, database %s, schema %s: change restore generation %s to %s.\nPlan ID: %s\n", next.Namespace, next.Database, next.Schema, previous, next.RestoreGeneration, id)
			})
			return p.result(nil)
		},
	}
	cmd.Flags().StringVar(&previous, "from-generation", "", "generation saved in the restored database")
	cmd.Flags().StringVar(&approved, "expect-plan", "", "execute only this reviewed generation change")
	_ = cmd.MarkFlagRequired("from-generation")
	return cmd
}

func redshiftRebindID(current redshift.Binding, next redshift.Target) string {
	t := current.Target
	return fieldhash.Sum("go-migrate/redshift/rebind/v1", t.Namespace, t.Database, t.Schema, t.RestoreGeneration, current.Instance, strconv.FormatInt(current.Revision, 10), next.RestoreGeneration)
}
