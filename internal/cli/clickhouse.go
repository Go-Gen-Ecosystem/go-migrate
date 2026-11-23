// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/clickhouse"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/spf13/cobra"
)

var errDDLUnconfirmed = errors.New("distributed DDL completion is unconfirmed")

func newInspectDDLCmd(g *globals) *cobra.Command {
	var entry string
	cmd := &cobra.Command{
		Use:   "inspect-ddl --cluster NAME --entry ENTRY",
		Short: "Check one ClickHouse distributed DDL queue entry on every configured target",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !g.json() && !strings.EqualFold(g.output, "text") {
				return fmt.Errorf("inspect-ddl supports text and json output: %w", migrate.ErrInvalidArgument)
			}
			cfg, err := g.loadConfig(config.ForDatabase)
			if err != nil {
				return err
			}
			opts, err := clickHouseOptions(cfg.Database)
			if err != nil {
				return err
			}
			db := chdriver.OpenDB(opts)
			defer func() { _ = db.Close() }()
			db.SetMaxOpenConns(1)
			ctx := cmd.Context()
			topology, err := clickhouse.SnapshotCluster(ctx, db, cfg.Database.Cluster)
			if err != nil {
				return err
			}
			report, err := clickhouse.InspectDDL(ctx, db, topology, entry)
			if err != nil {
				return err
			}
			p := newPrinter(cmd, g)
			render := func() {
				p.printf("%s  %s  %s\n", report.Cluster, report.Entry, report.State)
				for _, host := range report.Hosts {
					p.printf("  %s:%d  %s\n", host.Target.Host, host.Target.NativePort, host.Status)
				}
				if report.Reason != "" {
					p.printf("%s\n", report.Reason)
				}
			}
			if report.State != clickhouse.Complete {
				if !p.json {
					render()
				}
				return p.result(withData(errDDLUnconfirmed, report))
			}
			p.emit(report, render)
			return p.result(nil)
		},
	}
	cmd.Flags().StringVar(&entry, "entry", "", "exact entry from system.distributed_ddl_queue")
	_ = cmd.MarkFlagRequired("entry")
	return cmd
}

func clickHouseOptions(db config.Database) (*chdriver.Options, error) {
	if isClickHouseCloud(db.Driver) {
		return nil, clickHouseCloudUnavailable()
	}
	if !strings.EqualFold(db.Driver, config.ClickHouseDriver) || !strings.HasPrefix(db.DSN, "clickhouse://") {
		return nil, fmt.Errorf("expected a clickhouse:// connection URI: %w", migrate.ErrInvalidArgument)
	}
	if db.Host != "" || db.Port != 0 || db.User != "" || db.Password != "" || db.SSLMode != "" || len(db.Params) != 0 || db.ConnectTimeout < 0 || db.MaxOpenConns < 0 {
		return nil, fmt.Errorf("configure ClickHouse hosts, credentials and TLS in the connection URI: %w", migrate.ErrInvalidArgument)
	}
	opts, err := chdriver.ParseDSN(db.DSN)
	if err != nil {
		return nil, fmt.Errorf("invalid ClickHouse connection configuration: %w", migrate.ErrInvalidArgument)
	}
	opts.Auth.Database, err = config.ClickHouseDatabase(db.DSN, db.Name)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", migrate.ErrInvalidArgument, err)
	}
	if db.ConnectTimeout > 0 {
		opts.DialTimeout = db.ConnectTimeout
	}
	// Driver debug output must never replace or augment the CLI's JSON envelope.
	opts.Logger = slog.New(slog.DiscardHandler)
	return opts, nil
}

func newClickHouseClaimCmd(g *globals, resume bool) *cobra.Command {
	name, help := "inspect-claim", "Show the outstanding ClickHouse migration and its per-host DDL evidence"
	if resume {
		name, help = "resume", "Record an outstanding ClickHouse migration when all original targets report success"
	}
	return &cobra.Command{
		Use: name, Short: help, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withSession(cmd, func(ctx context.Context, s *session) error {
				ch, ok := s.native.(*clickHouseSession)
				if !ok {
					return fmt.Errorf("%s requires the ClickHouse driver: %w", name, migrate.ErrInvalidArgument)
				}
				p := newPrinter(cmd, g)
				if resume {
					if err := ch.journal.Resume(ctx); err != nil {
						return err
					}
					p.emit(map[string]bool{"dirty": false}, func() { p.printf("No unresolved ClickHouse claim.\n") })
					return p.result(nil)
				}
				claim, err := ch.journal.InspectClaim(ctx)
				if err != nil && claim == nil {
					return err
				}
				data := struct {
					Dirty bool                    `json:"dirty"`
					Claim *clickhouse.ClaimStatus `json:"claim,omitempty"`
				}{claim != nil, claim}
				render := func() {
					if claim == nil {
						p.printf("No unresolved ClickHouse claim.\n")
						return
					}
					p.printf("%s  %s  %s  %s\n", claim.Version, claim.Direction, claim.Token, claim.DDL.State)
					for _, h := range claim.DDL.Hosts {
						p.printf("  %s:%d  %s\n", h.Target.Host, h.Target.NativePort, h.Status)
					}
				}
				if err != nil {
					if !p.json {
						render()
					}
					return p.result(withData(err, data))
				}
				p.emit(data, render)
				return p.result(nil)
			})
		},
	}
}
