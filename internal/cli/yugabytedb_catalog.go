// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"fmt"
	"io/fs"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/yugabytedb"
)

func isYugabyteDB(driver string) bool { return strings.EqualFold(driver, config.YugabyteDBDriver) }

func yugabyteDBCreateError() error {
	return fmt.Errorf("native YugabyteDB scaffolding is unavailable; author version_description.up.sql with one CREATE TABLE and optional matching version_description.down.sql with DROP TABLE, then run lint --driver yugabytedb: %w", migrate.ErrInvalidArgument)
}

func (g *globals) validateYugabyteDBCatalog(ctx context.Context, cfg config.Config) error {
	if err := g.pairedSQLSourceOptions(cfg, "YugabyteDB"); err != nil {
		return err
	}
	return validateLocalNativeCatalog(ctx, cfg.Migrations.Dir, func(fsys fs.FS) error { _, err := yugabytedb.ParseCatalog(fsys); return err })
}
