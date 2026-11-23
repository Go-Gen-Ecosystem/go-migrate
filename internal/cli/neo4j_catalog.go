// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"fmt"
	"os"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/neo4j"
)

func isNeo4j(driver string) bool { return strings.EqualFold(driver, config.Neo4jDriver) }

func neo4jUnavailable() error {
	return fmt.Errorf("Neo4j database sessions are unavailable; use lint for offline schema catalog validation: %w", migrate.ErrInvalidArgument)
}

func neo4jCreateError() error {
	return fmt.Errorf("Neo4j SQL scaffolding is unavailable; author versioned .up.cypher and optional .down.cypher files manually and validate with lint --driver neo4j: %w", migrate.ErrInvalidArgument)
}

func (g *globals) validateNeo4jCatalog(ctx context.Context, cfg config.Config) error {
	m := cfg.Migrations
	if g.hasSQLSourceOptions(m) || cfg.Database.Cluster != "" {
		return fmt.Errorf("Neo4j schema validation requires local Cypher files without SQL source options, table overrides, lock settings, filters, baseline or cluster selectors: %w", migrate.ErrInvalidArgument)
	}
	if ctx == nil {
		return migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return neo4j.ValidateCatalog(os.DirFS(m.Dir))
}
