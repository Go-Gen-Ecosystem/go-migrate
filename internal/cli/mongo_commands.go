// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/mongodb"
	"github.com/spf13/cobra"
)

func newBootstrapCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use: "bootstrap", Short: "Explicitly initialize permanent native MongoDB migration control state",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withSession(cmd, func(ctx context.Context, s *session) error {
				if s.mongo == nil {
					return fmt.Errorf("bootstrap is only supported for native MongoDB: %w", migrate.ErrInvalidArgument)
				}
				if err := s.mongo.bootstrap(ctx); err != nil {
					return err
				}
				p := newPrinter(cmd, g)
				p.emit(map[string]bool{"bootstrapped": true}, func() { p.printf("MongoDB migration control state initialized.\n") })
				return p.result(nil)
			})
		},
	}
}

func runMongoCommand(ctx context.Context, p *printer, s *mongoSession, req mongodb.Request, dryRun, showSQL bool, expectedID string) error {
	if showSQL {
		return fmt.Errorf("--sql is not supported for MongoDB; use --dry-run to preview exact native commands: %w", migrate.ErrInvalidArgument)
	}
	if dryRun {
		plan, err := s.plan(ctx, req)
		if err != nil {
			return err
		}
		p.planData(plan, "mongodb")
		return p.result(nil)
	}
	if strings.TrimSpace(expectedID) == "" {
		return fmt.Errorf("MongoDB execution requires --expect-plan from an approved --dry-run: %w", migrate.ErrInvalidArgument)
	}
	data, err := s.run(ctx, req, expectedID)
	if err != nil {
		return p.result(withData(err, mongoRunData(data, err)))
	}
	verb := "Applied"
	if req.Direction == migrate.Down {
		verb = "Rolled back"
	}
	p.emit(data, func() {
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

// An unknown commit outcome carries no applied list: an empty list would
// incorrectly suggest that none of the transaction's effects committed.
func mongoRunData(data runJSON, err error) any {
	if errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		return nil
	}
	return data
}

func mongoStarterConfig(dsn, dir string) string {
	return fmt.Sprintf("# Native MongoDB commands require a writable replica set.\ndatabase:\n  driver: mongodb\n  dsn: %s\nmigrations:\n  dir: %s\n", strconv.Quote(dsn), strconv.Quote(dir))
}
