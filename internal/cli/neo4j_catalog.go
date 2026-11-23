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

func neo4jCreateError() error {
	return fmt.Errorf("Neo4j SQL scaffolding is unavailable; author versioned .up.cypher and optional .down.cypher files manually and validate with lint --driver neo4j: %w", migrate.ErrInvalidArgument)
}

func (g *globals) validateNeo4jCatalog(ctx context.Context, cfg config.Config) error {
	if err := g.neo4jSourceOptions(cfg); err != nil {
		return err
	}
	if ctx == nil {
		return migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return neo4j.ValidateCatalog(os.DirFS(cfg.Migrations.Dir))
}

func (g *globals) neo4jSourceOptions(cfg config.Config) error {
	if g.hasSQLSourceOptions(cfg.Migrations) || cfg.Database.Cluster != "" {
		return fmt.Errorf("Neo4j schema validation requires local Cypher files without SQL source options, table overrides, lock settings, filters, baseline or cluster selectors: %w", migrate.ErrInvalidArgument)
	}
	return nil
}
