// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/redshift"
)

// The runners retain engine-specific plans and physical evidence. This adapter
// shares only the one-step CLI contract, without introducing retry or bootstrap.
type singleSchemaRunner[P any] interface {
	Plan(context.Context, migrate.Direction) (P, error)
	Execute(context.Context, migrate.Direction, string) (P, error)
	Status(context.Context) (migrate.Status, error)
	Validate(context.Context) error
	Initialize(context.Context) error
}

type singleSchemaStep struct {
	id              string
	direction       migrate.Direction
	row             migrationJSON
	sql             string
	target          *rqliteReviewTargetJSON
	redshiftBinding *redshift.Binding
	ownershipMode   string
	warning         string
}

type singleSchemaSession[P any] struct {
	db      *sql.DB
	runner  singleSchemaRunner[P]
	name    string
	project func(P) singleSchemaStep
}

func (s *singleSchemaSession[P]) ready(ctx context.Context) error {
	if s == nil || s.runner == nil || s.project == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return ctx.Err()
}

func (s *singleSchemaSession[P]) engineName() string {
	if s == nil {
		return "Native schema driver"
	}
	return s.name
}

func (s *singleSchemaSession[P]) plan(ctx context.Context, req nativeRequest) (planJSON, error) {
	if err := validateSingleStepRequest(s.engineName(), req); err != nil {
		return planJSON{}, err
	}
	if err := s.ready(ctx); err != nil {
		return planJSON{}, err
	}
	plan, err := s.runner.Plan(ctx, req.Direction)
	if err != nil {
		return planJSON{}, err
	}
	step := s.project(plan)
	out := singleSchemaPlan(step.id, step.direction, step.row, step.sql)
	out.Target, out.OwnershipMode, out.Warning = step.target, step.ownershipMode, step.warning
	out.RedshiftBinding = step.redshiftBinding
	return out, nil
}

func (s *singleSchemaSession[P]) run(ctx context.Context, req nativeRequest, id string) (runJSON, error) {
	out := runJSON{Direction: req.Direction.String(), Applied: []migrationJSON{}}
	if err := validateSingleStepRequest(s.engineName(), req); err != nil {
		return out, err
	}
	if err := s.ready(ctx); err != nil {
		return out, err
	}
	if strings.TrimSpace(id) == "" {
		return out, migrate.ErrInvalidArgument
	}
	plan, err := s.runner.Execute(ctx, req.Direction, id)
	if err != nil {
		return out, err
	}
	step := s.project(plan)
	out.Target, out.OwnershipMode, out.Warning = step.target, step.ownershipMode, step.warning
	out.RedshiftBinding = step.redshiftBinding
	if step.row.Version != "" {
		out.Applied = append(out.Applied, step.row)
		if step.target != nil {
			target := *step.target
			target.JournalRevision++
			out.Target = &target
		}
	}
	return out, nil
}

func (s *singleSchemaSession[P]) status(ctx context.Context) (statusJSON, error) {
	if err := s.ready(ctx); err != nil {
		return statusJSON{}, err
	}
	status, err := s.runner.Status(ctx)
	if err != nil {
		return statusJSON{}, err
	}
	return newStatus(&status), nil
}

func (s *singleSchemaSession[P]) validate(ctx context.Context) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	return s.runner.Validate(ctx)
}

func (s *singleSchemaSession[P]) bootstrap(ctx context.Context) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	return s.runner.Initialize(ctx)
}

func resumeSingleSchemaClaim[P any](ctx context.Context, s *singleSchemaSession[P], token string) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	resumer, ok := s.runner.(interface {
		Resume(context.Context, string) error
	})
	if !ok {
		return migrate.ErrInvalidArgument
	}
	return resumer.Resume(ctx, token)
}

func (s *singleSchemaSession[P]) close() error {
	if s != nil && s.db != nil {
		if err := s.db.Close(); err != nil {
			return fmt.Errorf("disconnect from %s failed", s.name)
		}
	}
	return nil
}
