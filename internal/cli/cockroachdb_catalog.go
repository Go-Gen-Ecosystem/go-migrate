// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"fmt"
	"io/fs"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cockroachdb"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

func isCockroachDB(driver string) bool { return strings.EqualFold(driver, config.CockroachDBDriver) }

func cockroachDBCreateError() error {
	return fmt.Errorf("native CockroachDB scaffolding is unavailable; author version_description.up.sql with one CREATE TABLE and optional matching version_description.down.sql with DROP TABLE, then run lint --driver cockroachdb: %w", migrate.ErrInvalidArgument)
}

func (g *globals) validateCockroachDBCatalog(ctx context.Context, cfg config.Config) error {
	if err := g.pairedSQLSourceOptions(cfg, "CockroachDB"); err != nil {
		return err
	}
	return validateLocalNativeCatalog(ctx, cfg.Migrations.Dir, func(fsys fs.FS) error { _, err := cockroachdb.ParseCatalog(fsys); return err })
}
