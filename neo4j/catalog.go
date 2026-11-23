// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package neo4j plans and runs versioned node index and uniqueness constraint
// migrations. ParseCatalog and ValidateCatalog can be used offline.
package neo4j

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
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
type migrationPair struct {
	metadata   Migration
	stem       string
	statements statementPair
}

const (
	maxCatalogFiles = 10000
	maxCatalogBytes = 64 << 20
	maxFileBytes    = 64 << 10
)

var migrationName = regexp.MustCompile(`(?i)^([0-9]+(?:\.[0-9]+)*)_(.+)\.(up|down)\.cypher$`)
var numericVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)

// ParseCatalog recursively loads <numeric/dotted-version>_<description>.up.cypher
// and optional matching .down.cypher files, each with one admitted schema command.
// Versions use the shared numeric comparison/canonicalization, including version
// zero. Hidden paths and ancillary files are skipped; SQL/JSON contamination,
// nonregular migrations, conflicting names/directions and unpaired Down fail.
// Empty catalogs are valid. Limits: 10,000 files, 64 MiB total, 64 KiB per file,
// 128-byte versions/identifiers, and 16 distinct ordered properties per statement.
// Supported identifiers are ASCII names, optionally backtick-quoted. Actual
// identifier case is preserved; GoMigrateControl and gomigrate_* are reserved.
func ParseCatalog(fsys fs.FS) (*Catalog, error) {
	if fsys == nil {
		return nil, fmt.Errorf("neo4j catalog: nil filesystem: %w", migrate.ErrInvalidArgument)
	}
	catalog := &Catalog{statements: make(map[string]statementPair)}
	pairs := make(map[string]*migrationPair)
	var ordered []*migrationPair
	files, bytes := 0, 0
	err := fs.WalkDir(fsys, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name != "." && strings.HasPrefix(entry.Name(), ".") {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		ext := strings.ToLower(path.Ext(name))
		if ext == ".sql" || ext == ".json" {
			return fmt.Errorf("%s: expected native Cypher migrations: %w", name, migrate.ErrInvalidArgument)
		}
		if ext != ".cypher" {
			return nil
		}
		if entry.Type()&fs.ModeType != 0 {
			return fmt.Errorf("%s: migration must be a regular file: %w", name, migrate.ErrInvalidArgument)
		}
		match := migrationName.FindStringSubmatch(entry.Name())
		if match == nil || len(match[1]) > 128 {
			return fmt.Errorf("%s: expected <version>_<description>.up.cypher or .down.cypher: %w", name, migrate.ErrBadFileName)
		}
		description := strings.TrimSpace(strings.ReplaceAll(match[2], "_", " "))
		if description == "" {
			return fmt.Errorf("%s: empty description: %w", name, migrate.ErrBadFileName)
		}
		version := source.Canonical(match[1])
		stem := name[:len(name)-len(match[3])-len(".cypher")-1]
		pair := pairs[version]
		if pair == nil {
			pair = &migrationPair{metadata: Migration{Version: version, Description: description}, stem: stem}
			pairs[version] = pair
			ordered = append(ordered, pair)
		} else if pair.stem != stem {
			return fmt.Errorf("%s: conflicting canonical version %s: %w", name, version, migrate.ErrDuplicateVersion)
		}
		up := strings.EqualFold(match[3], "up")
		if (up && pair.metadata.UpFile != "") || (!up && pair.metadata.DownFile != "") {
			return fmt.Errorf("%s: duplicate direction for version %s: %w", name, version, migrate.ErrDuplicateVersion)
		}
		files++
		if files > maxCatalogFiles {
			return fmt.Errorf("neo4j catalog: file limit exceeded: %w", migrate.ErrInvalidArgument)
		}
		data, err := readMigration(fsys, name, maxCatalogBytes-bytes)
		if err != nil {
			return err
		}
		bytes += len(data)
		statement, err := compileStatement(data)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if up {
			pair.metadata.UpFile, pair.statements.up = name, statement
		} else {
			pair.metadata.DownFile, pair.statements.down = name, statement
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, pair := range ordered {
		if pair.metadata.UpFile == "" {
			return nil, fmt.Errorf("%s: %w", pair.metadata.DownFile, migrate.ErrMissingUp)
		}
		pair.metadata.Reversible = pair.metadata.DownFile != ""
		hash := sha256.Sum256([]byte(pair.statements.up.Cypher))
		pair.metadata.Checksum = hex.EncodeToString(hash[:])
		catalog.migrations = append(catalog.migrations, pair.metadata)
		catalog.statements[pair.metadata.Version] = pair.statements
	}
	slices.SortFunc(catalog.migrations, func(a, b Migration) int { return source.Compare(a.Version, b.Version) })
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

func readMigration(fsys fs.FS, name string, remaining int) (data []byte, err error) {
	file, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	limit := min(maxFileBytes, remaining)
	data, err = io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("%s: Cypher input size limit exceeded: %w", name, migrate.ErrInvalidArgument)
	}
	return data, nil
}
