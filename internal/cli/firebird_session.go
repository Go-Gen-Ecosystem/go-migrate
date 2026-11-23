// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/firebird"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	risklint "github.com/go-gen-ecosystem/go-migrate/internal/lint"
	"github.com/go-gen-ecosystem/go-migrate/internal/script"
)

type firebirdSession struct {
	db     *sql.DB
	runner *firebird.Runner
}

var _ nativeSession = (*firebirdSession)(nil)

func (g *globals) openFirebird(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	controlOnly := operation == "bootstrap" || operation == "receipt"
	if !controlOnly {
		switch operation {
		case "plan", "up", "down", "apply", "rollback", "status", "validate":
		default:
			return nil, fmt.Errorf("%s is unsupported for native Firebird migrations: %w", operation, migrate.ErrInvalidArgument)
		}
	}
	if ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Database.Cluster != "" {
		return nil, fmt.Errorf("the Firebird driver does not support a ClickHouse cluster selector: %w", migrate.ErrInvalidArgument)
	}
	var catalog *firebird.Catalog
	var err error
	if !controlOnly {
		if err := g.firebirdSourceOptions(cfg); err != nil {
			return nil, err
		}
		catalog, err = firebird.ParseCatalog(os.DirFS(cfg.Migrations.Dir))
		if err != nil {
			return nil, err
		}
	}
	db, err := config.OpenFirebird(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}
	s := &firebirdSession{db: db}
	s.runner, err = firebird.NewRunner(db, catalog)
	if err != nil {
		return nil, errors.Join(err, s.close())
	}
	return &session{native: s, cfg: cfg, dialect: config.FirebirdDriver}, nil
}

func (s *firebirdSession) plan(ctx context.Context, req nativeRequest) (planJSON, error) {
	if err := validateSingleStepRequest("Firebird", req); err != nil {
		return planJSON{}, err
	}
	if s == nil || s.runner == nil || ctx == nil {
		return planJSON{}, migrate.ErrInvalidArgument
	}
	plan, err := s.runner.Plan(ctx, req.Direction)
	if err != nil {
		return planJSON{}, err
	}
	return singleSchemaPlan(plan.ID, plan.Direction, describeFirebirdPlan(plan), plan.SQL), nil
}

func (s *firebirdSession) run(ctx context.Context, req nativeRequest, expectedID string) (runJSON, error) {
	out := runJSON{Direction: req.Direction.String(), Applied: []migrationJSON{}}
	if err := validateSingleStepRequest("Firebird", req); err != nil {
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
		out.Applied = append(out.Applied, describeFirebirdPlan(plan))
	}
	return out, nil
}

// The MCP apply gate uses the exact immutable canonical Up being approved,
// not a second filesystem catalog read. Execute rechecks the ID atomically.
func (s *firebirdSession) checkApply(ctx context.Context, req nativeRequest, expectedID string) ([]migrate.Finding, error) {
	if err := validateSingleStepRequest("Firebird", req); err != nil {
		return nil, err
	}
	if req.Direction != migrate.Up || s == nil || s.runner == nil || ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	plan, err := s.runner.Plan(ctx, req.Direction)
	if err != nil {
		return nil, nativeGrantError(err)
	}
	if plan.ID != expectedID {
		return nil, migrate.ErrPlanChanged
	}
	return firebirdApplyFindings(plan), nil
}

func firebirdApplyFindings(plan firebird.Plan) []migrate.Finding {
	if plan.Version == "" {
		return nil
	}
	issues := risklint.Check(risklint.Migration{Dialect: config.FirebirdDriver, Up: []string{plan.SQL}, Versioned: true, Reversible: plan.Reversible, Lexical: script.Lexical{Firebird: true}})
	var out []migrate.Finding
	for _, issue := range issues {
		if issue.Severity == risklint.Error {
			out = append(out, migrate.Finding{Rule: issue.Rule, Severity: string(issue.Severity), Message: issue.Message, Hint: issue.Hint, Version: plan.Version, Source: plan.Source, Statement: issue.Statement, SQL: issue.SQL})
		}
	}
	return out
}

func describeFirebirdPlan(plan firebird.Plan) migrationJSON {
	return migrationJSON{Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum}
}

func (s *firebirdSession) status(ctx context.Context) (statusJSON, error) {
	if s == nil || s.runner == nil || ctx == nil {
		return statusJSON{}, migrate.ErrInvalidArgument
	}
	status, err := s.runner.Status(ctx)
	if err != nil {
		return statusJSON{}, err
	}
	return newStatus(&status), nil
}

func (s *firebirdSession) validate(ctx context.Context) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.runner.Validate(ctx)
}

func (s *firebirdSession) bootstrap(ctx context.Context) error {
	if s == nil || s.runner == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return s.runner.Initialize(ctx)
}

func (s *firebirdSession) close() error {
	if s != nil && s.db != nil {
		if err := s.db.Close(); err != nil {
			return errors.New("disconnect from Firebird failed")
		}
	}
	return nil
}
