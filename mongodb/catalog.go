// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package mongodb loads native MongoDB command catalogs and runs versioned
// migrations on replica sets using the official Go driver.
package mongodb

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Migration is a metadata snapshot. Version uses the SQL catalog's numeric
// canonicalization and ordering. Description replaces filename underscores with
// spaces. Checksum is the hexadecimal SHA-256 of length-framed, ordered Up BSON
// commands, including every semantic value, field order and BSON type. JSON
// whitespace does not affect it. Down commands are excluded, as with SQL
// migration checksums. Reversible means a validated Down file exists.
type Migration struct {
	Version, Description, Checksum string
	Reversible                     bool
	UpFile, DownFile               string
}

// Catalog retains private command bytes. Its returned metadata and commands
// are copies and can be used independently by concurrent readers.
type Catalog struct {
	migrations []Migration
	commands   map[string]commandPair
}

type commandPair struct{ up, down []bson.Raw }
type migrationFiles struct {
	metadata Migration
	stem     string
	commands commandPair
}

const (
	maxCatalogBytes    = 64 << 20
	maxCatalogFiles    = 10000
	maxFileCommands    = 10000
	maxCatalogCommands = 100000
	maxCommandBytes    = 16 << 20
	maxJSONDepth       = 100
)

var migrationName = regexp.MustCompile(`(?i)^([0-9]+(?:\.[0-9]+)*)_(.+)\.(up|down)\.json$`)
var numericVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)

// OpenCatalog recursively loads <numeric-version>_<description>.up.json and
// optional same-stem .down.json files. Versions compare numerically, including
// dotted versions and insignificant zeros. Repeatable, SQL and misnamed JSON
// migrations are rejected; hidden paths and ancillary non-JSON files are skipped.
// Empty files, empty arrays, duplicate keys at any depth and unpaired Down fail.
// Each file is a JSON array of actual database commands, decoded directly to
// ordered BSON with the official driver's Extended JSON decoder. Payloads are
// retained; filters and updates are never synthesized or reconstructed.
//
// The initial transaction-oriented profile allows insert, update, delete,
// create and createIndexes on ordinary application collections. Only their
// explicitly supported fields are accepted. Session/transaction/database and
// writeConcern fields belong to the runner and cannot appear here.
// Collections beginning system. or gomigrate_ are reserved. This is offline
// structural validation; server version, authorization and transaction support
// still require online checks by a caller.
//
// Limits: 10,000 migration files, 64 MiB of input, 10,000 commands per file,
// 100,000 commands total, 16 MiB per JSON/BSON command and JSON nesting depth 100.
// Errors identify the filename and one-based command index without including
// document values or raw decoder errors. An empty filesystem is a valid catalog.
func OpenCatalog(fsys fs.FS) (*Catalog, error) {
	if fsys == nil {
		return nil, fmt.Errorf("mongodb catalog: nil filesystem: %w", migrate.ErrInvalidArgument)
	}
	c := &Catalog{commands: make(map[string]commandPair)}
	pairs := make(map[string]*migrationFiles)
	var discovery []*migrationFiles
	var totalBytes int64
	files, commands := 0, 0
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
		if ext == ".sql" {
			return fmt.Errorf("%s: SQL is not supported in a MongoDB command catalog", name)
		}
		if ext != ".json" {
			return nil
		}
		if entry.Type()&fs.ModeType != 0 {
			return fmt.Errorf("%s: migration must be a regular file", name)
		}
		match := migrationName.FindStringSubmatch(entry.Name())
		if match == nil {
			return fmt.Errorf("%s: expected <version>_<description>.up.json or .down.json", name)
		}
		description := strings.TrimSpace(strings.ReplaceAll(match[2], "_", " "))
		if description == "" {
			return fmt.Errorf("%s: migration description is empty", name)
		}
		version := source.Canonical(match[1])
		stem := name[:len(name)-len(match[3])-len(".json")-1]
		pair := pairs[version]
		if pair == nil {
			pair = &migrationFiles{metadata: Migration{Version: version, Description: description}, stem: stem}
			pairs[version] = pair
			discovery = append(discovery, pair)
		} else if pair.stem != stem {
			return fmt.Errorf("%s: conflicting names for canonical version %s: %w", name, version, migrate.ErrDuplicateVersion)
		}
		up := strings.EqualFold(match[3], "up")
		if up && pair.metadata.UpFile != "" || !up && pair.metadata.DownFile != "" {
			return fmt.Errorf("%s: duplicate direction for version %s: %w", name, version, migrate.ErrDuplicateVersion)
		}
		files++
		if files > maxCatalogFiles {
			return errors.New("mongodb catalog: migration file limit exceeded")
		}
		data, err := readCatalogFile(fsys, name, int64(maxCatalogBytes)-totalBytes)
		if err != nil {
			return err
		}
		totalBytes += int64(len(data))
		parsed, err := parseCommands(data, name, maxCatalogCommands-commands)
		if err != nil {
			return err
		}
		commands += len(parsed)
		if up {
			pair.metadata.UpFile = name
			pair.commands.up = parsed
		} else {
			pair.metadata.DownFile = name
			pair.commands.down = parsed
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, pair := range discovery {
		if pair.metadata.UpFile == "" {
			return nil, fmt.Errorf("%s: %w", pair.metadata.DownFile, migrate.ErrMissingUp)
		}
		pair.metadata.Reversible = pair.metadata.DownFile != ""
		pair.metadata.Checksum = commandChecksum(pair.commands.up)
		c.migrations = append(c.migrations, pair.metadata)
		c.commands[pair.metadata.Version] = pair.commands
	}
	sort.Slice(c.migrations, func(i, j int) bool { return source.Compare(c.migrations[i].Version, c.migrations[j].Version) < 0 })
	return c, nil
}

// Migrations returns independent metadata in ascending numeric version order.
func (c *Catalog) Migrations() []Migration {
	if c == nil {
		return nil
	}
	return slices.Clone(c.migrations)
}

// Commands returns ordered, independent BSON copies for a canonical-equivalent
// version and direction. Missing Down returns migrate.ErrIrreversible; invalid
// versions/directions and missing versions use the root package's sentinels.
func (c *Catalog) Commands(version string, dir migrate.Direction) ([]bson.Raw, error) {
	commands, err := c.commandsFor(version, dir)
	if err != nil {
		return nil, err
	}
	result := make([]bson.Raw, len(commands))
	for i, command := range commands {
		result[i] = slices.Clone(command)
	}
	return result, nil
}

// ExtendedJSON renders the ordered commands for review. Each string contains
// one canonical Extended JSON document with its original BSON types and field
// order, including compound index key order.
func (c *Catalog) ExtendedJSON(version string, dir migrate.Direction) ([]string, error) {
	commands, err := c.commandsFor(version, dir)
	if err != nil {
		return nil, err
	}
	result := make([]string, len(commands))
	for i, command := range commands {
		text, err := bson.MarshalExtJSON(command, true, false)
		if err != nil {
			return nil, fmt.Errorf("mongodb: cannot render command %d for review", i+1)
		}
		result[i] = string(text)
	}
	return result, nil
}

// commandsFor is package-private, immutable access for planning/execution.
// Only the public accessor exposes copies that callers can modify.
func (c *Catalog) commandsFor(version string, dir migrate.Direction) ([]bson.Raw, error) {
	if c == nil || dir != migrate.Up && dir != migrate.Down {
		return nil, migrate.ErrInvalidArgument
	}
	if !numericVersion.MatchString(version) {
		return nil, migrate.ErrInvalidVersion
	}
	pair, ok := c.commands[source.Canonical(version)]
	if !ok {
		return nil, migrate.ErrVersionNotFound
	}
	commands := pair.up
	if dir == migrate.Down {
		commands = pair.down
		if len(commands) == 0 {
			return nil, migrate.ErrIrreversible
		}
	}
	return commands, nil
}

func readCatalogFile(fsys fs.FS, name string, limit int64) (data []byte, err error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	data, err = io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s: MongoDB catalog input byte limit exceeded", name)
	}
	return data, nil
}

func commandError(name string, index int, message string) error {
	return fmt.Errorf("%s: command %d: %s", name, index, message)
}

func parseCommands(data []byte, name string, remaining int) ([]bson.Raw, error) {
	if !utf8.Valid(data) {
		return nil, commandError(name, 1, "invalid JSON encoding")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if opening, err := d.Token(); err != nil || opening != json.Delim('[') {
		return nil, commandError(name, 1, "expected a nonempty JSON command array")
	}
	var commands []bson.Raw
	for d.More() {
		index := len(commands) + 1
		if index > maxFileCommands || index > remaining {
			return nil, commandError(name, index, "command count limit exceeded")
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, commandError(name, index, "invalid JSON command")
		}
		if len(value) > maxCommandBytes {
			return nil, commandError(name, index, "command byte limit exceeded")
		}
		if !validJSONDocument(value) {
			return nil, commandError(name, index, "invalid, duplicate-key or excessively nested JSON document")
		}
		var raw bson.Raw
		if bson.UnmarshalExtJSON(value, false, &raw) != nil || raw.Validate() != nil {
			return nil, commandError(name, index, "invalid Extended JSON command")
		}
		if len(raw) > maxCommandBytes {
			return nil, commandError(name, index, "BSON command byte limit exceeded")
		}
		if message := validateCommand(raw); message != "" {
			return nil, commandError(name, index, message)
		}
		commands = append(commands, raw)
	}
	if closing, err := d.Token(); err != nil || closing != json.Delim(']') || len(commands) == 0 {
		return nil, commandError(name, max(1, len(commands)), "expected a complete nonempty command array")
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, commandError(name, len(commands), "unexpected data after command array")
	}
	return commands, nil
}

func validJSONDocument(data []byte) bool {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	opening, err := d.Token()
	if err != nil || opening != json.Delim('{') {
		return false
	}
	if !walkJSON(d, json.Delim('{'), 1) {
		return false
	}
	_, err = d.Token()
	return err == io.EOF
}

func walkJSON(d *json.Decoder, opening json.Delim, depth int) bool {
	if depth > maxJSONDepth {
		return false
	}
	seen := make(map[string]bool)
	for d.More() {
		if opening == '{' {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[name] {
				return false
			}
			seen[name] = true
		}
		value, err := d.Token()
		if err != nil {
			return false
		}
		if nested, ok := value.(json.Delim); ok {
			if nested != '{' && nested != '[' || !walkJSON(d, nested, depth+1) {
				return false
			}
		}
	}
	closing, err := d.Token()
	expected := json.Delim('}')
	if opening == '[' {
		expected = ']'
	}
	return err == nil && closing == expected
}

func commandChecksum(commands []bson.Raw) string {
	h := sha256.New()
	_, _ = h.Write([]byte("go-migrate/mongodb/up/v1\x00"))
	var frame [8]byte
	binary.BigEndian.PutUint64(frame[:], uint64(len(commands)))
	_, _ = h.Write(frame[:])
	for _, command := range commands {
		binary.BigEndian.PutUint64(frame[:], uint64(len(command)))
		_, _ = h.Write(frame[:])
		_, _ = h.Write(command)
	}
	return hex.EncodeToString(h.Sum(nil))
}
