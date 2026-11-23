// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/neo4j"
	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

type neo4jSession struct {
	driver  bolt.Driver
	runner  *neo4j.Runner
	journal *neo4j.Journal
}

var _ nativeSession = (*neo4jSession)(nil)

func (g *globals) openNeo4j(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	controlOnly := nativeControlOperation(operation)
	if !controlOnly {
		switch operation {
		case "plan", "up", "down", "apply", "rollback", "status", "validate":
		default:
			return nil, fmt.Errorf("%s is unsupported for native Neo4j migrations: %w", operation, migrate.ErrInvalidArgument)
		}
		if err := g.neo4jSourceOptions(cfg); err != nil {
			return nil, err
		}
	}
	if ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Database.Cluster != "" {
		return nil, fmt.Errorf("Neo4j does not support a ClickHouse cluster selector: %w", migrate.ErrInvalidArgument)
	}
	driver, database, err := config.OpenNeo4j(cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", migrate.ErrInvalidArgument, err)
	}
	s := &neo4jSession{driver: driver}
	if controlOnly {
		s.journal, err = neo4j.NewJournal(driver, database)
	} else {
		s.runner, err = neo4j.NewRunner(driver, database, os.DirFS(cfg.Migrations.Dir))
	}
	if err != nil {
		return nil, errors.Join(err, s.close())
	}
	return &session{native: s, cfg: cfg, dialect: config.Neo4jDriver}, nil
}

func (s *neo4jSession) plan(ctx context.Context, req nativeRequest) (planJSON, error) {
	if err := validateSingleStepRequest("Neo4j", req); err != nil {
		return planJSON{}, err
	}
	if s == nil || s.runner == nil || ctx == nil {
		return planJSON{}, migrate.ErrInvalidArgument
	}
	plan, err := s.runner.Plan(ctx, req.Direction)
	if err != nil {
		return planJSON{}, err
	}
	return singleSchemaPlan(plan.ID, plan.Direction, describeNeo4jPlan(plan), plan.Cypher), nil
}

func (s *neo4jSession) run(ctx context.Context, req nativeRequest, expectedID string) (runJSON, error) {
	out := runJSON{Direction: req.Direction.String(), Applied: []migrationJSON{}}
	if err := validateSingleStepRequest("Neo4j", req); err != nil {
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
		out.Applied = append(out.Applied, describeNeo4jPlan(plan))
	}
	return out, nil
}

func describeNeo4jPlan(plan neo4j.Plan) migrationJSON {
	return migrationJSON{Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum}
}

func (s *neo4jSession) status(ctx context.Context) (statusJSON, error) {
	if s == nil || s.runner == nil || ctx == nil {
		return statusJSON{}, migrate.ErrInvalidArgument
	}
	status, err := s.runner.Status(ctx)
	if err != nil {
		return statusJSON{}, err
	}
	return newStatus(&status), nil
}

func (s *neo4jSession) validate(ctx context.Context) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	_, err := s.runner.Plan(ctx, migrate.Up)
	return err
}

func (s *neo4jSession) bootstrap(ctx context.Context) error {
	if s == nil || s.journal == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.journal.Initialize(ctx)
}

func (s *neo4jSession) resume(ctx context.Context) error {
	if s == nil || s.journal == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.journal.Resume(ctx)
}

func (s *neo4jSession) cancelClaim(ctx context.Context, token string) error {
	if s == nil || s.journal == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.journal.CancelClaim(ctx, token)
}

type neo4jStatementJSON struct {
	Kind       neo4j.Kind `json:"kind"`
	Name       string     `json:"name"`
	Label      string     `json:"label,omitempty"`
	Properties []string   `json:"properties"`
	Cypher     string     `json:"cypher"`
}

type neo4jClaimJSON struct {
	Version             string             `json:"version"`
	Direction           string             `json:"direction"`
	Token               string             `json:"token"`
	Predecessor         string             `json:"predecessor"`
	Statement           neo4jStatementJSON `json:"statement"`
	Witness             bool               `json:"witness"`
	PredecessorExists   bool               `json:"predecessor_exists"`
	Ready               bool               `json:"ready"`
	SchemaExists        bool               `json:"schema_exists"`
	SchemaType          string             `json:"schema_type"`
	SchemaLabel         string             `json:"schema_label"`
	SchemaState         string             `json:"schema_state"`
	SchemaProperties    []string           `json:"schema_properties"`
	CancellationToken   string             `json:"cancellation_token"`
	CancellationWitness bool               `json:"cancellation_witness"`
	CancellationReady   bool               `json:"cancellation_ready"`
}

func describeNeo4jClaim(claim *neo4j.ClaimStatus) *neo4jClaimJSON {
	if claim == nil {
		return nil
	}
	return &neo4jClaimJSON{
		Version: claim.Version, Direction: claim.Direction, Token: claim.Token, Predecessor: claim.Predecessor,
		Statement: neo4jStatementJSON{Kind: claim.Statement.Kind, Name: claim.Statement.Name, Label: claim.Statement.Label, Properties: append([]string{}, claim.Statement.Properties...), Cypher: claim.Statement.Cypher},
		Witness:   claim.Witness, PredecessorExists: claim.PredecessorExists, Ready: claim.Ready,
		SchemaExists: claim.SchemaExists, SchemaType: claim.SchemaType, SchemaLabel: claim.SchemaLabel, SchemaState: claim.SchemaState,
		SchemaProperties: append([]string{}, claim.SchemaProperties...), CancellationToken: claim.CancellationToken,
		CancellationWitness: claim.CancellationWitness, CancellationReady: claim.CancellationReady,
	}
}

func (s *neo4jSession) inspectClaim(ctx context.Context, p *printer) error {
	if s == nil || s.journal == nil || ctx == nil || p == nil {
		return migrate.ErrInvalidArgument
	}
	claim, err := s.journal.InspectClaim(ctx)
	if err != nil && claim == nil {
		return err
	}
	data := struct {
		Dirty bool            `json:"dirty"`
		Claim *neo4jClaimJSON `json:"claim,omitempty"`
	}{claim != nil, describeNeo4jClaim(claim)}
	render := func() {
		if claim == nil {
			p.printf("No unresolved Neo4j claim.\n")
			return
		}
		p.printf("%s  %s  token=%s\n", claim.Version, claim.Direction, claim.Token)
		p.printf("  Success witness: %t | Predecessor: %t | Completion proved: %t\n", claim.Witness, claim.PredecessorExists, claim.Ready)
		p.printf("  Cancellation witness: %t | Cancellation proved: %t\n", claim.CancellationWitness, claim.CancellationReady)
		p.printf("  Schema: exists=%t type=%s state=%s\n", claim.SchemaExists, claim.SchemaType, claim.SchemaState)
		p.printf("  Cypher: %s\n", claim.Statement.Cypher)
	}
	return emitNativeClaim(p, data, render, err)
}

func (s *neo4jSession) close() error {
	if s == nil || s.driver == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.driver.Close(ctx); err != nil {
		return errors.New("Neo4j disconnect failed")
	}
	return nil
}
