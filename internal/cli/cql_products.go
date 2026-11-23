// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"os"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cassandra"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlrunner"
	"github.com/go-gen-ecosystem/go-migrate/scylladb"
)

func prepareCassandra(dir string) (cqlRunnerFactory, error) {
	catalog, err := cassandra.ParseCatalog(os.DirFS(dir))
	if err != nil {
		return nil, err
	}
	return func(s *gocql.Session, keyspace string) (*cqlRunnerAPI, error) {
		runner, err := cassandra.NewRunner(s, keyspace, catalog)
		if err != nil {
			return nil, err
		}
		return bindCQLRunner[cassandra.Plan](runner), nil
	}, nil
}
func cassandraJournal(s *gocql.Session, keyspace string) (*cqlJournalAPI, error) {
	journal, err := cassandra.NewJournal(s, keyspace)
	if err != nil {
		return nil, err
	}
	return bindCQLJournal[cassandra.ClaimStatus](journal), nil
}
func prepareScyllaDB(dir string) (cqlRunnerFactory, error) {
	catalog, err := scylladb.ParseCatalog(os.DirFS(dir))
	if err != nil {
		return nil, err
	}
	return func(s *gocql.Session, keyspace string) (*cqlRunnerAPI, error) {
		runner, err := scylladb.NewRunner(s, keyspace, catalog)
		if err != nil {
			return nil, err
		}
		return bindCQLRunner[scylladb.Plan](runner), nil
	}, nil
}
func scyllaDBJournal(s *gocql.Session, keyspace string) (*cqlJournalAPI, error) {
	journal, err := scylladb.NewJournal(s, keyspace)
	if err != nil {
		return nil, err
	}
	return bindCQLJournal[scylladb.ClaimStatus](journal), nil
}

type cqlPlan interface{ cassandra.Plan | scylladb.Plan }
type cqlClaim interface {
	cassandra.ClaimStatus | scylladb.ClaimStatus
}

func bindCQLRunner[P cqlPlan](runner interface {
	Plan(context.Context, migrate.Direction) (P, error)
	Execute(context.Context, migrate.Direction, string) (P, error)
	Status(context.Context) (migrate.Status, error)
}) *cqlRunnerAPI {
	return &cqlRunnerAPI{
		plan: func(ctx context.Context, dir migrate.Direction) (cqlrunner.Plan, error) {
			p, e := runner.Plan(ctx, dir)
			return cqlrunner.Plan(p), e
		},
		execute: func(ctx context.Context, dir migrate.Direction, id string) (cqlrunner.Plan, error) {
			p, e := runner.Execute(ctx, dir, id)
			return cqlrunner.Plan(p), e
		},
		status: runner.Status,
	}
}
func bindCQLJournal[C cqlClaim](journal interface {
	Initialize(context.Context) error
	Resume(context.Context) error
	InspectClaim(context.Context) (*C, error)
}) *cqlJournalAPI {
	return &cqlJournalAPI{initialize: journal.Initialize, resume: journal.Resume, inspect: func(ctx context.Context) (*cqlrunner.ClaimStatus, error) {
		c, e := journal.InspectClaim(ctx)
		if c == nil {
			return nil, e
		}
		converted := cqlrunner.ClaimStatus(*c)
		return &converted, e
	}}
}
