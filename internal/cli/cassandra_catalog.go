// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"fmt"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cassandra"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

func isCassandra(driver string) bool { return strings.EqualFold(driver, config.CassandraDriver) }

func cassandraUnavailable() error {
	return fmt.Errorf("only offline Cassandra CQL validation is supported; database sessions are unavailable: %w", migrate.ErrInvalidArgument)
}

func cassandraCreateError() error {
	return fmt.Errorf("native Cassandra scaffolding is unavailable; author .up.cql and optional .down.cql files manually and validate with lint --driver cassandra: %w", migrate.ErrInvalidArgument)
}

func (g *globals) validateCassandraCatalog(ctx context.Context, cfg config.Config) error {
	if g.hasSQLSourceOptions(cfg.Migrations) || cfg.Database.Cluster != "" {
		return fmt.Errorf("native Cassandra CQL validation requires local files without SQL source options, history overrides, lock settings, filters, baseline or cluster selectors: %w", migrate.ErrInvalidArgument)
	}
	return validateLocalNativeCatalog(ctx, cfg.Migrations.Dir, cassandra.ValidateCatalog)
}
