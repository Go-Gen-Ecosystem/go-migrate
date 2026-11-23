// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"fmt"
	"io/fs"
	"strings"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cassandra"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/scylladb"
)

type cqlRunnerFactory func(*gocql.Session, string) (*cqlRunnerAPI, error)
type cqlProduct struct {
	name     string
	open     func(context.Context, config.Database) (*gocql.Session, string, error)
	prepare  func(string) (cqlRunnerFactory, error)
	journal  func(*gocql.Session, string) (*cqlJournalAPI, error)
	validate func(fs.FS) error
}

// Product bindings retain independent engine constructors and approval domains;
// only the CLI rendering, request guards and operator controls are shared.
var cqlProducts = map[string]cqlProduct{
	config.CassandraDriver: {name: "Cassandra", open: config.OpenCassandra, prepare: prepareCassandra, journal: cassandraJournal, validate: cassandra.ValidateCatalog},
	config.ScyllaDBDriver:  {name: "ScyllaDB", open: config.OpenScyllaDB, prepare: prepareScyllaDB, journal: scyllaDBJournal, validate: scylladb.ValidateCatalog},
}

func cqlCreateError(driver string) error {
	profile, ok := cqlProducts[strings.ToLower(driver)]
	if !ok {
		return nil
	}
	return fmt.Errorf("native %s scaffolding is unavailable; author .up.cql and optional .down.cql files manually and validate with lint --driver %s: %w", profile.name, strings.ToLower(driver), migrate.ErrInvalidArgument)
}
func (g *globals) validateCQLCatalog(ctx context.Context, cfg config.Config) error {
	if err := g.cqlSourceOptions(cfg); err != nil {
		return err
	}
	profile, ok := cqlProducts[strings.ToLower(cfg.Database.Driver)]
	if !ok {
		return migrate.ErrInvalidArgument
	}
	return validateLocalNativeCatalog(ctx, cfg.Migrations.Dir, profile.validate)
}
func (g *globals) cqlSourceOptions(cfg config.Config) error {
	profile, ok := cqlProducts[strings.ToLower(cfg.Database.Driver)]
	if !ok {
		return migrate.ErrInvalidArgument
	}
	if g.hasSQLSourceOptions(cfg.Migrations) || cfg.Database.Cluster != "" {
		return fmt.Errorf("native %s CQL validation requires local files without SQL source options, history overrides, lock settings, filters, baseline or cluster selectors: %w", profile.name, migrate.ErrInvalidArgument)
	}
	return nil
}
