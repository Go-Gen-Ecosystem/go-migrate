// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"fmt"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

func isFirebird(driver string) bool { return strings.EqualFold(driver, config.FirebirdDriver) }

func firebirdCreateError() error {
	return fmt.Errorf("native Firebird scaffolding is unavailable; author version_description.up.sql with one CREATE TABLE and optional matching version_description.down.sql with DROP TABLE, then review lint --driver firebird and up --sql: %w", migrate.ErrInvalidArgument)
}

func (g *globals) firebirdSourceOptions(cfg config.Config) error {
	if g.hasSQLSourceOptions(cfg.Migrations) || cfg.Database.Cluster != "" {
		return fmt.Errorf("native Firebird requires local paired table SQL without SQL source options, history overrides, lock settings, filters, baseline or cluster selectors: %w", migrate.ErrInvalidArgument)
	}
	return nil
}
