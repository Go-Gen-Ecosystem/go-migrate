// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"fmt"
	"strings"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlrunner"
)

type cqlSession struct {
	name    string
	session *gocql.Session
	runner  *cqlRunnerAPI
	journal *cqlJournalAPI
}
type cqlRunnerAPI struct {
	plan    func(context.Context, migrate.Direction) (cqlrunner.Plan, error)
	execute func(context.Context, migrate.Direction, string) (cqlrunner.Plan, error)
	status  func(context.Context) (migrate.Status, error)
}
type cqlJournalAPI struct {
	initialize func(context.Context) error
	resume     func(context.Context) error
	inspect    func(context.Context) (*cqlrunner.ClaimStatus, error)
}

var _ nativeSession = (*cqlSession)(nil)
var _ nativeRecoverySession = (*cqlSession)(nil)

func (g *globals) openCQL(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	profile, ok := cqlProducts[strings.ToLower(cfg.Database.Driver)]
	if !ok {
		return nil, migrate.ErrInvalidArgument
	}
	controlOnly := false
	switch operation {
	case "bootstrap", "inspect-claim", "resume":
		controlOnly = true
	case "plan", "up", "down", "apply", "rollback", "status", "validate":
	default:
		return nil, fmt.Errorf("%s is unsupported for native %s migrations: %w", operation, profile.name, migrate.ErrInvalidArgument)
	}
	if ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Database.Cluster != "" {
		return nil, fmt.Errorf("the %s driver does not support a ClickHouse cluster selector: %w", profile.name, migrate.ErrInvalidArgument)
	}
	var factory cqlRunnerFactory
	var err error
	if !controlOnly {
		if err := g.cqlSourceOptions(cfg); err != nil {
			return nil, err
		}
		factory, err = profile.prepare(cfg.Migrations.Dir)
		if err != nil {
			return nil, err
		}
	}
	connection, keyspace, err := profile.open(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}
	s := &cqlSession{name: profile.name, session: connection}
	if controlOnly {
		s.journal, err = profile.journal(connection, keyspace)
	} else {
		s.runner, err = factory(connection, keyspace)
	}
	if err != nil {
		_ = s.close()
		return nil, err
	}
	return &session{native: s, cfg: cfg, dialect: strings.ToLower(cfg.Database.Driver)}, nil
}

func (s *cqlSession) plan(ctx context.Context, req nativeRequest) (planJSON, error) {
	if err := validateSingleStepRequest(s.productName(), req); err != nil {
		return planJSON{}, err
	}
	if s == nil || s.runner == nil || ctx == nil {
		return planJSON{}, migrate.ErrInvalidArgument
	}
	plan, err := s.runner.plan(ctx, req.Direction)
	if err != nil {
		return planJSON{}, err
	}
	return singleSchemaPlan(plan.ID, plan.Direction, describeCQLPlan(plan), plan.CQL), nil
}

func (s *cqlSession) run(ctx context.Context, req nativeRequest, expectedID string) (runJSON, error) {
	out := runJSON{Direction: req.Direction.String(), Applied: []migrationJSON{}}
	if err := validateSingleStepRequest(s.productName(), req); err != nil {
		return out, err
	}
	if s == nil || s.runner == nil || ctx == nil || strings.TrimSpace(expectedID) == "" {
		return out, migrate.ErrInvalidArgument
	}
	plan, err := s.runner.execute(ctx, req.Direction, expectedID)
	if err != nil {
		return out, err
	}
	if plan.Version != "" {
		out.Applied = append(out.Applied, describeCQLPlan(plan))
	}
	return out, nil
}

func describeCQLPlan(plan cqlrunner.Plan) migrationJSON {
	return migrationJSON{Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum, NoTransaction: true}
}

func (s *cqlSession) status(ctx context.Context) (statusJSON, error) {
	if s == nil || s.runner == nil || ctx == nil {
		return statusJSON{}, migrate.ErrInvalidArgument
	}
	status, err := s.runner.status(ctx)
	if err != nil {
		return statusJSON{}, err
	}
	return newStatus(&status), nil
}

func (s *cqlSession) validate(ctx context.Context) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	_, err := s.runner.plan(ctx, migrate.Up)
	return err
}

func (s *cqlSession) bootstrap(ctx context.Context) error {
	if s == nil || s.journal == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.journal.initialize(ctx)
}

func (s *cqlSession) resume(ctx context.Context) error {
	if s == nil || s.journal == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.journal.resume(ctx)
}

type cqlClaimJSON struct {
	Token      string `json:"token"`
	Version    string `json:"version"`
	Direction  string `json:"direction"`
	Table      string `json:"table"`
	BeforeID   string `json:"before_id,omitempty"`
	ExpectedID string `json:"expected_id,omitempty"`
}

func describeCQLClaim(claim *cqlrunner.ClaimStatus) *cqlClaimJSON {
	if claim == nil {
		return nil
	}
	return &cqlClaimJSON{Token: claim.Token, Version: claim.Version, Direction: claim.Direction, Table: claim.Table, BeforeID: claim.BeforeID, ExpectedID: claim.ExpectedID}
}

func (s *cqlSession) inspectClaim(ctx context.Context, p *printer) error {
	if s == nil || s.journal == nil || ctx == nil || p == nil {
		return migrate.ErrInvalidArgument
	}
	claim, err := s.journal.inspect(ctx)
	if err != nil && claim == nil {
		return err
	}
	data := struct {
		Dirty bool          `json:"dirty"`
		Claim *cqlClaimJSON `json:"claim,omitempty"`
	}{claim != nil, describeCQLClaim(claim)}
	render := func() {
		if claim == nil {
			p.printf("No unresolved %s claim.\n", s.productName())
			return
		}
		p.printf("%s  %s  token=%s\n", claim.Version, claim.Direction, claim.Token)
		p.printf("  Table: %s | Previous ID: %s | Expected ID: %s\n", claim.Table, claim.BeforeID, claim.ExpectedID)
	}
	return emitNativeClaim(p, data, render, err)
}

func (s *cqlSession) close() error {
	if s != nil && s.session != nil {
		s.session.Close()
	}
	return nil
}

func (s *cqlSession) productName() string {
	if s == nil || s.name == "" {
		return "CQL"
	}
	return s.name
}
