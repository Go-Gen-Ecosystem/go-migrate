// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package nativecatalog

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// LoadTables loads versioned SQL pairs in which each Up creates a distinct
// table and its optional Down drops that same table. The entry constructor
// keeps each compiler's private representation without another catalog copy.
// Render runs only for an admitted Up, once all pair checks have passed.
func LoadTables[T, E any](fsys fs.FS, compile func([]byte) (T, error), describe func(T) (name string, create bool), render func(T) string, entry func(migrate.Migration, T, T) E) ([]E, error) {
	if describe == nil || render == nil || entry == nil {
		return nil, migrate.ErrInvalidArgument
	}
	pairs, err := Load(fsys, ".sql", compile)
	if err != nil {
		return nil, err
	}
	entries := make([]E, 0, len(pairs))
	tables := make(map[string]string, len(pairs))
	for _, p := range pairs {
		upName, upCreate := describe(p.Up)
		if !upCreate {
			return nil, fmt.Errorf("%s: expected CREATE TABLE: %w", p.UpFile, migrate.ErrInvalidArgument)
		}
		if previous, exists := tables[upName]; exists {
			return nil, fmt.Errorf("%s: table already created by %s: %w", p.UpFile, previous, migrate.ErrInvalidArgument)
		}
		tables[upName] = p.UpFile
		name := p.UpFile
		if p.DownFile != "" {
			downName, downCreate := describe(p.Down)
			if downCreate || downName != upName {
				return nil, fmt.Errorf("%s: rollback must drop the table from %s: %w", p.DownFile, p.UpFile, migrate.ErrInvalidArgument)
			}
			name += " | " + p.DownFile
		}
		digest := sha256.Sum256([]byte(render(p.Up)))
		metadata := migrate.Migration{Version: p.Version, Description: p.Description, Source: name,
			Checksum: hex.EncodeToString(digest[:]), Reversible: p.DownFile != ""}
		entries = append(entries, entry(metadata, p.Up, p.Down))
	}
	return entries, nil
}
