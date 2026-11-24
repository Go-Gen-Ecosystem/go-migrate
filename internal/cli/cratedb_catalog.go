// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"io/fs"

	"github.com/go-gen-ecosystem/go-migrate/cratedb"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

func (g *globals) validateCrateDBCatalog(ctx context.Context, cfg config.Config) error {
	if err := g.pairedSQLSourceOptions(cfg, "CrateDB"); err != nil {
		return err
	}
	return validateLocalNativeCatalog(ctx, cfg.Migrations.Dir, func(fsys fs.FS) error {
		_, err := cratedb.ParseCatalog(fsys)
		return err
	})
}
