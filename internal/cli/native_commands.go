// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"fmt"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/spf13/cobra"
)

func newBootstrapCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use: "bootstrap", Short: "Explicitly initialize permanent native migration control state",
		Long: "Explicitly initialize native migration control state. For QL this may create the local file; previews require an existing database. For rqlite, first use rqlite-target enroll with the independently supplied deployment and restore generation; bootstrap provisions only the journal and never enrolls or rotates a target.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withSession(cmd, func(ctx context.Context, s *session) error {
				if s.native == nil {
					return fmt.Errorf("bootstrap is only supported for native migrations: %w", migrate.ErrInvalidArgument)
				}
				if err := s.native.bootstrap(ctx); err != nil {
					return err
				}
				p := newPrinter(cmd, g)
				profile, _ := nativeProfileFor(s.dialect)
				p.emit(map[string]bool{"bootstrapped": true}, func() { p.printf("%s migration control state initialized.\n", profile.name) })
				return p.result(nil)
			})
		},
	}
}

func runNativeCommand(ctx context.Context, p *printer, s *session, req nativeRequest, dryRun, showSQL bool, expectedID string) error {
	profile, _ := nativeProfileFor(s.dialect)
	if showSQL && !profile.sqlPreview {
		return fmt.Errorf("--sql is not supported for MongoDB; use --dry-run to preview exact native commands: %w", migrate.ErrInvalidArgument)
	}
	if dryRun || showSQL {
		plan, err := s.native.plan(ctx, req)
		if err != nil {
			return err
		}
		p.planData(plan, s.dialect)
		return p.result(nil)
	}
	if strings.TrimSpace(expectedID) == "" {
		return fmt.Errorf("%s execution requires --expect-plan from an approved --dry-run: %w", profile.name, migrate.ErrInvalidArgument)
	}
	data, err := s.native.run(ctx, req, expectedID)
	if err != nil {
		return p.result(withData(err, nativeRunData(data, err)))
	}
	verb := "Applied"
	if req.Direction == migrate.Down {
		verb = "Rolled back"
	}
	p.emit(data, func() {
		p.rqliteTarget(data.Target)
		p.cloudReview(data.nativeReviewMetadata)
		if data.OwnershipMode != "" {
			p.printf("Ownership mode: %s\nWarning: %s\n", data.OwnershipMode, data.Warning)
		}
		if len(data.Applied) == 0 {
			p.printf("Nothing to do.\n")
			return
		}
		for _, migration := range data.Applied {
			p.printf("%s %s (%s)\n", verb, migration.label(), migration.Description)
		}
		p.printf("%s %d migration(s).\n", verb, len(data.Applied))
	})
	return p.result(nil)
}
