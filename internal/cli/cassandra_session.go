// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"fmt"
	"os"
	"strings"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cassandra"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

type cassandraSession struct {
	session *gocql.Session
	runner  *cassandra.Runner
	journal *cassandra.Journal
}

var _ nativeSession = (*cassandraSession)(nil)
var _ nativeRecoverySession = (*cassandraSession)(nil)

func (g *globals) openCassandra(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	controlOnly := false
	switch operation {
	case "bootstrap", "inspect-claim", "resume":
		controlOnly = true
	case "plan", "up", "down", "apply", "rollback", "status", "validate":
	default:
		return nil, fmt.Errorf("%s is unsupported for native Cassandra migrations: %w", operation, migrate.ErrInvalidArgument)
	}
	if ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Database.Cluster != "" {
		return nil, fmt.Errorf("the Cassandra driver does not support a ClickHouse cluster selector: %w", migrate.ErrInvalidArgument)
	}
	var catalog *cassandra.Catalog
	var err error
	if !controlOnly {
		if err := g.cassandraSourceOptions(cfg); err != nil {
			return nil, err
		}
		catalog, err = cassandra.ParseCatalog(os.DirFS(cfg.Migrations.Dir))
		if err != nil {
			return nil, err
		}
	}
	connection, keyspace, err := config.OpenCassandra(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}
	s := &cassandraSession{session: connection}
	if controlOnly {
		s.journal, err = cassandra.NewJournal(connection, keyspace)
	} else {
		s.runner, err = cassandra.NewRunner(connection, keyspace, catalog)
	}
	if err != nil {
		_ = s.close()
		return nil, err
	}
	return &session{native: s, cfg: cfg, dialect: config.CassandraDriver}, nil
}

func (s *cassandraSession) plan(ctx context.Context, req nativeRequest) (planJSON, error) {
	if err := validateSingleStepRequest("Cassandra", req); err != nil {
		return planJSON{}, err
	}
	if s == nil || s.runner == nil || ctx == nil {
		return planJSON{}, migrate.ErrInvalidArgument
	}
	plan, err := s.runner.Plan(ctx, req.Direction)
	if err != nil {
		return planJSON{}, err
	}
	return singleSchemaPlan(plan.ID, plan.Direction, describeCassandraPlan(plan), plan.CQL), nil
}

func (s *cassandraSession) run(ctx context.Context, req nativeRequest, expectedID string) (runJSON, error) {
	out := runJSON{Direction: req.Direction.String(), Applied: []migrationJSON{}}
	if err := validateSingleStepRequest("Cassandra", req); err != nil {
		return out, err
	}
	if s == nil || s.runner == nil || ctx == nil || strings.TrimSpace(expectedID) == "" {
		return out, migrate.ErrInvalidArgument
	}
	plan, err := s.runner.Execute(ctx, req.Direction, expectedID)
	if err != nil {
		return out, err
	}
	if plan.Version != "" {
		out.Applied = append(out.Applied, describeCassandraPlan(plan))
	}
	return out, nil
}

func describeCassandraPlan(plan cassandra.Plan) migrationJSON {
	return migrationJSON{Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum, NoTransaction: true}
}

func (s *cassandraSession) status(ctx context.Context) (statusJSON, error) {
	if s == nil || s.runner == nil || ctx == nil {
		return statusJSON{}, migrate.ErrInvalidArgument
	}
	status, err := s.runner.Status(ctx)
	if err != nil {
		return statusJSON{}, err
	}
	return newStatus(&status), nil
}

func (s *cassandraSession) validate(ctx context.Context) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	_, err := s.runner.Plan(ctx, migrate.Up)
	return err
}

func (s *cassandraSession) bootstrap(ctx context.Context) error {
	if s == nil || s.journal == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.journal.Initialize(ctx)
}

func (s *cassandraSession) resume(ctx context.Context) error {
	if s == nil || s.journal == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.journal.Resume(ctx)
}

type cassandraClaimJSON struct {
	Token      string `json:"token"`
	Version    string `json:"version"`
	Direction  string `json:"direction"`
	Table      string `json:"table"`
	BeforeID   string `json:"before_id,omitempty"`
	ExpectedID string `json:"expected_id,omitempty"`
}

func describeCassandraClaim(claim *cassandra.ClaimStatus) *cassandraClaimJSON {
	if claim == nil {
		return nil
	}
	return &cassandraClaimJSON{Token: claim.Token, Version: claim.Version, Direction: claim.Direction, Table: claim.Table, BeforeID: claim.BeforeID, ExpectedID: claim.ExpectedID}
}

func (s *cassandraSession) inspectClaim(ctx context.Context, p *printer) error {
	if s == nil || s.journal == nil || ctx == nil || p == nil {
		return migrate.ErrInvalidArgument
	}
	claim, err := s.journal.InspectClaim(ctx)
	if err != nil && claim == nil {
		return err
	}
	data := struct {
		Dirty bool                `json:"dirty"`
		Claim *cassandraClaimJSON `json:"claim,omitempty"`
	}{claim != nil, describeCassandraClaim(claim)}
	render := func() {
		if claim == nil {
			p.printf("No unresolved Cassandra claim.\n")
			return
		}
		p.printf("%s  %s  token=%s\n", claim.Version, claim.Direction, claim.Token)
		p.printf("  Table: %s | Previous ID: %s | Expected ID: %s\n", claim.Table, claim.BeforeID, claim.ExpectedID)
	}
	return emitNativeClaim(p, data, render, err)
}

func (s *cassandraSession) close() error {
	if s != nil && s.session != nil {
		s.session.Close()
	}
	return nil
}
