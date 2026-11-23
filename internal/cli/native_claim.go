// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"fmt"
	"regexp"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/spf13/cobra"
)

// Recovery is deliberately separate from the MCP-facing nativeSession surface.
type nativeRecoverySession interface {
	inspectClaim(context.Context, *printer) error
	resume(context.Context) error
}

func newNativeClaimCmd(g *globals, resume bool) *cobra.Command {
	name, help := "inspect-claim", "Show an outstanding native migration claim and its recovery evidence"
	if resume {
		name, help = "resume", "Record a native migration claim only when its committed outcome is proved"
	}
	return &cobra.Command{
		Use: name, Short: help, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withSession(cmd, func(ctx context.Context, s *session) error {
				recovery, ok := s.native.(nativeRecoverySession)
				if !ok {
					return fmt.Errorf("%s requires a native recovery driver: %w", name, migrate.ErrInvalidArgument)
				}
				p := newPrinter(cmd, g)
				if !resume {
					return recovery.inspectClaim(ctx, p)
				}
				if err := recovery.resume(ctx); err != nil {
					return err
				}
				profile, _ := nativeProfileFor(s.dialect)
				p.emit(map[string]bool{"dirty": false}, func() { p.printf("No unresolved %s claim.\n", profile.name) })
				return p.result(nil)
			})
		},
	}
}

var operatorClaimToken = regexp.MustCompile(`^[0-9a-f]{32}$`)

func newCancelClaimCmd(g *globals) *cobra.Command {
	var token string
	cmd := &cobra.Command{
		Use: "cancel-claim --token TOKEN", Short: "Fence a specific unresolved Neo4j claim without running its application Cypher",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !operatorClaimToken.MatchString(token) {
				return fmt.Errorf("cancel-claim requires the exact claim token from inspect-claim: %w", migrate.ErrInvalidArgument)
			}
			return g.withSession(cmd, func(ctx context.Context, s *session) error {
				native, ok := s.native.(*neo4jSession)
				if !ok {
					return fmt.Errorf("cancel-claim requires Neo4j: %w", migrate.ErrInvalidArgument)
				}
				if err := native.journal.CancelClaim(ctx, token); err != nil {
					return err
				}
				p := newPrinter(cmd, g)
				p.emit(map[string]bool{"canceled": true}, func() { p.printf("Neo4j claim cancellation confirmed.\n") })
				return p.result(nil)
			})
		},
	}
	cmd.Flags().StringVar(&token, "token", "", "exact pending claim token from inspect-claim")
	_ = cmd.MarkFlagRequired("token")
	return cmd
}

func emitNativeClaim(p *printer, data any, render func(), err error) error {
	if err != nil {
		if !p.json {
			render()
		}
		return p.result(withData(err, data))
	}
	p.emit(data, render)
	return p.result(nil)
}
