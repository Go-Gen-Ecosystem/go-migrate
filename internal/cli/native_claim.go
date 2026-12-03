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

type nativeClaimInspector interface {
	inspectClaim(context.Context, *printer) error
}
type nativeTokenResumer interface {
	resumeClaim(context.Context, string) error
}
type nativeClaimCanceler interface {
	cancelClaim(context.Context, string) error
}

func newNativeClaimCmd(g *globals, resume bool) *cobra.Command {
	var token string
	name, help := "inspect-claim", "Show an outstanding native migration claim and its recovery evidence"
	if resume {
		name, help = "resume", "Record a native migration claim only when its committed outcome is proved"
	}
	cmd := &cobra.Command{
		Use: name, Short: help, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if resume && cmd.Flags().Changed("token") && !operatorClaimToken.MatchString(token) {
				return fmt.Errorf("resume requires the exact claim token from inspect-claim: %w", migrate.ErrInvalidArgument)
			}
			return g.withSession(cmd, func(ctx context.Context, s *session) error {
				inspector, ok := s.native.(nativeClaimInspector)
				if !ok {
					return fmt.Errorf("%s requires a native recovery driver: %w", name, migrate.ErrInvalidArgument)
				}
				p := newPrinter(cmd, g)
				if !resume {
					return inspector.inspectClaim(ctx, p)
				}
				if err := resumeNativeClaim(ctx, s, token); err != nil {
					return err
				}
				emitNativeResume(p, s)
				return p.result(nil)
			})
		},
	}
	if resume {
		cmd.Flags().StringVar(&token, "token", "", "exact pending claim token from inspect-claim (required for CockroachDB, YugabyteDB and CrateDB)")
	}
	return cmd
}

func emitNativeResume(p *printer, s *session) {
	profile, _ := nativeProfileFor(s.dialect)
	if _, tokenBound := s.native.(nativeTokenResumer); tokenBound {
		// An idempotent receipt for this token may coexist with a later claim.
		// Confirm only the requested recovery, never global cleanliness.
		p.emit(map[string]bool{"resumed": true}, func() { p.printf("%s claim recovery confirmed.\n", profile.name) })
		return
	}
	p.emit(map[string]bool{"dirty": false}, func() { p.printf("No unresolved %s claim.\n", profile.name) })
}

func resumeNativeClaim(ctx context.Context, s *session, token string) error {
	if ctx == nil || s == nil {
		return migrate.ErrInvalidArgument
	}
	if recovery, ok := s.native.(nativeTokenResumer); ok {
		if !operatorClaimToken.MatchString(token) {
			return fmt.Errorf("resume requires --token from inspect-claim: %w", migrate.ErrInvalidArgument)
		}
		return recovery.resumeClaim(ctx, token)
	}
	if token != "" {
		return fmt.Errorf("this native driver resumes its current claim without --token: %w", migrate.ErrInvalidArgument)
	}
	if recovery, ok := s.native.(nativeRecoverySession); ok {
		return recovery.resume(ctx)
	}
	return fmt.Errorf("resume requires a native recovery driver: %w", migrate.ErrInvalidArgument)
}

var operatorClaimToken = regexp.MustCompile(`^[0-9a-f]{32}$`)

func newCancelClaimCmd(g *globals) *cobra.Command {
	var token string
	cmd := &cobra.Command{
		Use: "cancel-claim --token TOKEN", Short: "Fence a specific unresolved native claim without running application DDL",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !operatorClaimToken.MatchString(token) {
				return fmt.Errorf("cancel-claim requires the exact claim token from inspect-claim: %w", migrate.ErrInvalidArgument)
			}
			return g.withSession(cmd, func(ctx context.Context, s *session) error {
				native, ok := s.native.(nativeClaimCanceler)
				if !ok {
					return fmt.Errorf("cancel-claim requires a native cancellation driver: %w", migrate.ErrInvalidArgument)
				}
				if err := native.cancelClaim(ctx, token); err != nil {
					return err
				}
				p := newPrinter(cmd, g)
				profile, _ := nativeProfileFor(s.dialect)
				p.emit(map[string]bool{"canceled": true}, func() { p.printf("%s claim cancellation confirmed.\n", profile.name) })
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
