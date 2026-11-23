// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package mongodb

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"slices"
	"sort"
	"strconv"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// Request selects native migrations. Up with no Target selects all pending
// migrations; an explicit Target must exist. Down defaults to one applied
// migration, or selects versions strictly above Target. Target "0" also uses
// that strict comparison, preserving an explicitly registered version 0.
// Steps is only for Down and cannot be combined with Target.
type Request struct {
	Direction migrate.Direction
	Target    string
	Steps     int
}

// Plan is an independent metadata snapshot, in execution order. ID binds the
// deployment, database, immutable coordinator identity, revision, active history,
// canonical selector and actual ordered BSON commands for the chosen direction.
type Plan struct {
	ID         string
	Migrations []Migration
	Direction  migrate.Direction
}

type historyRow struct {
	Version  string `bson:"_id"`
	Checksum string `bson:"checksum"`
	Rank     int64  `bson:"rank"`
}

func makePlan(c *Catalog, deploymentID, database, targetID string, revision int64, history []historyRow, req Request) (Plan, error) {
	if c == nil || deploymentID == "" || database == "" || targetID == "" || revision < 0 {
		return Plan{}, fmt.Errorf("mongodb plan: invalid catalog or coordinator identity: %w", migrate.ErrInvalidArgument)
	}
	req, err := canonicalRequest(c, req)
	if err != nil {
		return Plan{}, err
	}
	byVersion := make(map[string]Migration, len(c.migrations))
	for _, migration := range c.migrations {
		byVersion[migration.Version] = migration
	}
	rows, err := validateHistory(c, history, byVersion)
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{Direction: req.Direction, Migrations: make([]Migration, 0)}
	if req.Direction == migrate.Up {
		applied := make(map[string]bool, len(rows))
		for _, row := range rows {
			applied[row.Version] = true
		}
		for _, migration := range c.migrations {
			if !applied[migration.Version] && (req.Target == "" || source.Compare(migration.Version, req.Target) <= 0) {
				plan.Migrations = append(plan.Migrations, migration)
			}
		}
	} else {
		if req.Target == "" && req.Steps > len(rows) {
			return Plan{}, migrate.ErrNotEnoughApplied
		}
		for i := len(rows) - 1; i >= 0; i-- {
			if req.Target != "" && source.Compare(rows[i].Version, req.Target) <= 0 {
				continue
			}
			if req.Target == "" && len(plan.Migrations) == req.Steps {
				break
			}
			migration := byVersion[rows[i].Version]
			if !migration.Reversible {
				return Plan{}, fmt.Errorf("version %s: %w", migration.Version, migrate.ErrIrreversible)
			}
			plan.Migrations = append(plan.Migrations, migration)
		}
	}
	id, err := planFingerprint(c, deploymentID, database, targetID, revision, rows, req, plan.Migrations)
	if err != nil {
		return Plan{}, err
	}
	plan.ID = id
	return plan, nil
}

func canonicalRequest(c *Catalog, req Request) (Request, error) {
	if req.Direction != migrate.Up && req.Direction != migrate.Down || req.Steps < 0 || req.Direction == migrate.Up && req.Steps != 0 || req.Target != "" && req.Steps != 0 {
		return Request{}, migrate.ErrInvalidArgument
	}
	if req.Target != "" {
		if !numericVersion.MatchString(req.Target) {
			return Request{}, migrate.ErrInvalidVersion
		}
		req.Target = source.Canonical(req.Target)
		_, known := c.commands[req.Target]
		known = known || req.Direction == migrate.Down && req.Target == "0"
		if !known {
			return Request{}, migrate.ErrVersionNotFound
		}
	}
	if req.Direction == migrate.Down && req.Target == "" && req.Steps == 0 {
		req.Steps = 1
	}
	return req, nil
}

func validateHistory(c *Catalog, history []historyRow, byVersion map[string]Migration) ([]historyRow, error) {
	rows := slices.Clone(history)
	versions := make(map[string]bool, len(rows))
	ranks := make(map[int64]bool, len(rows))
	for _, row := range rows {
		checksum, err := hex.DecodeString(row.Checksum)
		if !numericVersion.MatchString(row.Version) || source.Canonical(row.Version) != row.Version || err != nil || len(checksum) != sha256.Size || row.Rank <= 0 || versions[row.Version] || ranks[row.Rank] {
			return nil, fmt.Errorf("mongodb plan: invalid or duplicate history row: %w", migrate.ErrInvalidArgument)
		}
		versions[row.Version], ranks[row.Rank] = true, true
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Rank < rows[j].Rank })
	var problems []error
	for i, row := range rows {
		migration, known := byVersion[row.Version]
		switch {
		case !known:
			problems = append(problems, fmt.Errorf("version %s: %w", row.Version, migrate.ErrMissingMigration))
		case migration.Checksum != row.Checksum:
			problems = append(problems, fmt.Errorf("version %s: %w", row.Version, migrate.ErrChecksumMismatch))
		}
		if i > 0 && source.Compare(rows[i-1].Version, row.Version) >= 0 {
			problems = append(problems, migrate.ErrOutOfOrder)
		}
	}
	if len(rows) > 0 {
		latest := rows[0].Version
		for _, row := range rows {
			if source.Compare(row.Version, latest) > 0 {
				latest = row.Version
			}
		}
		for _, migration := range c.migrations {
			if !versions[migration.Version] && source.Compare(migration.Version, latest) < 0 {
				problems = append(problems, fmt.Errorf("version %s: %w", migration.Version, migrate.ErrOutOfOrder))
			}
		}
	}
	if err := errors.Join(problems...); err != nil {
		return nil, err
	}
	return rows, nil
}

func planFingerprint(c *Catalog, deploymentID, database, targetID string, revision int64, history []historyRow, req Request, migrations []Migration) (string, error) {
	h := sha256.New()
	for _, field := range []string{"go-migrate/mongodb/plan/v1", deploymentID, database, targetID, strconv.FormatInt(revision, 10), req.Direction.String(), req.Target, strconv.Itoa(req.Steps), strconv.Itoa(len(history))} {
		planField(h, []byte(field))
	}
	for _, row := range history {
		planField(h, []byte(row.Version))
		planField(h, []byte(row.Checksum))
		planField(h, []byte(strconv.FormatInt(row.Rank, 10)))
	}
	planField(h, []byte(strconv.Itoa(len(migrations))))
	for _, migration := range migrations {
		planField(h, []byte(migration.Version))
		planField(h, []byte(migration.Checksum))
		// Catalog bytes are private and immutable. Hash them directly; the
		// public Commands method intentionally copies payloads for callers.
		commands, err := c.commandsFor(migration.Version, req.Direction)
		if err != nil {
			return "", err
		}
		planField(h, []byte(strconv.Itoa(len(commands))))
		for _, command := range commands {
			planField(h, command)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func planField(h hash.Hash, value []byte) {
	var frame [8]byte
	binary.BigEndian.PutUint64(frame[:], uint64(len(value)))
	_, _ = h.Write(frame[:])
	_, _ = h.Write(value)
}
