// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package neo4j plans and runs versioned node index and uniqueness constraint
// migrations. ParseCatalog and ValidateCatalog can be used offline.
package neo4j

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io/fs"
	"regexp"
	"slices"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// Migration is an independent metadata snapshot. Checksum is SHA-256 of the
// exact canonical Up Cypher, covering ordered, case-sensitive schema identifiers.
// Keyword case, alias spelling, comments and whitespace do not change it. Down
// is excluded, as in SQL catalogs. A rollback plan binds the selected Down Cypher.
type Migration struct {
	Version, Description, Checksum string
	UpFile, DownFile               string
	Reversible                     bool
}

// Catalog stores immutable metadata and compiled schema statements privately.
type Catalog struct {
	migrations []Migration
	statements map[string]statementPair
	digest     string
}

type statementPair struct{ up, down Statement }

const (
	maxCatalogFiles = nativecatalog.MaxFiles
	maxFileBytes    = nativecatalog.MaxFileBytes
)

var numericVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)

// ParseCatalog recursively loads <numeric/dotted-version>_<description>.up.cypher
// and optional matching .down.cypher files, each with one admitted schema command.
// Versions use the shared numeric comparison/canonicalization, including version
// zero. Hidden paths and ancillary files are skipped; SQL/JSON/CQL contamination,
// nonregular migrations, conflicting names/directions and unpaired Down fail.
// Empty catalogs are valid. Limits: 10,000 files, 64 MiB total, 64 KiB per file,
// 128-byte versions/identifiers, and 16 distinct ordered properties per statement.
// Supported identifiers are ASCII names, optionally backtick-quoted. Actual
// identifier case is preserved; GoMigrateControl and gomigrate_* are reserved.
func ParseCatalog(fsys fs.FS) (*Catalog, error) {
	pairs, err := nativecatalog.Load(fsys, ".cypher", compileStatement)
	if err != nil {
		return nil, err
	}
	catalog := &Catalog{
		migrations: slices.Grow([]Migration(nil), len(pairs)),
		statements: make(map[string]statementPair, len(pairs)),
	}
	for _, pair := range pairs {
		hash := sha256.Sum256([]byte(pair.Up.Cypher))
		catalog.migrations = append(catalog.migrations, Migration{
			Version: pair.Version, Description: pair.Description, Checksum: hex.EncodeToString(hash[:]),
			UpFile: pair.UpFile, DownFile: pair.DownFile, Reversible: pair.DownFile != "",
		})
		catalog.statements[pair.Version] = statementPair{up: pair.Up, down: pair.Down}
	}
	catalog.digest = catalogDigest(catalog)
	return catalog, nil
}

// Compute the immutable part of the approval once, in version order. The Up
// checksum already covers the canonical statement. Include exact Down Cypher
// and source paths so an edited rollback or renamed file requires review.
func catalogDigest(c *Catalog) string {
	h := sha256.New()
	_, _ = h.Write([]byte("go-migrate/neo4j/catalog/v1\x00"))
	var length [8]byte
	for _, m := range c.migrations {
		for _, field := range [...]string{m.Version, m.UpFile, m.DownFile, m.Checksum, c.statements[m.Version].down.Cypher} {
			binary.BigEndian.PutUint64(length[:], uint64(len(field)))
			_, _ = h.Write(length[:])
			_, _ = h.Write([]byte(field))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ValidateCatalog checks native schema migrations without a database connection.
func ValidateCatalog(fsys fs.FS) error {
	_, err := ParseCatalog(fsys)
	return err
}

// Migrations returns metadata copied in ascending numeric version order.
func (c *Catalog) Migrations() []Migration {
	if c == nil {
		return nil
	}
	return slices.Clone(c.migrations)
}

// Statement returns an independent typed statement for a canonical-equivalent
// version. Missing Down returns ErrIrreversible; invalid/missing selectors retain
// the root package's sentinel identities.
func (c *Catalog) Statement(version string, direction migrate.Direction) (Statement, error) {
	if c == nil {
		return Statement{}, migrate.ErrInvalidArgument
	}
	if len(version) > 128 || !numericVersion.MatchString(version) {
		return Statement{}, migrate.ErrInvalidVersion
	}
	if direction != migrate.Up && direction != migrate.Down {
		return Statement{}, migrate.ErrInvalidArgument
	}
	pair, ok := c.statements[source.Canonical(version)]
	if !ok {
		return Statement{}, migrate.ErrVersionNotFound
	}
	statement := pair.up
	if direction == migrate.Down {
		statement = pair.down
		if statement.Kind == "" {
			return Statement{}, migrate.ErrIrreversible
		}
	}
	statement.Properties = slices.Clone(statement.Properties)
	return statement, nil
}
