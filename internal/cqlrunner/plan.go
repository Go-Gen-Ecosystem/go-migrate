// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cqlrunner

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"slices"
	"strconv"
	"strings"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// Plan describes one reviewed CQL change. An empty Version means there is no
// pending Up migration. CQL contains the exact qualified command to dispatch.
type Plan struct {
	ID, Version, Description, Source, Checksum, CQL string
	Direction                                       migrate.Direction
}

type selection struct {
	file             Migration
	create, selected Statement
	beforeID         string
}

func executionCatalog(c *catalog, domain string) (string, error) {
	if c == nil {
		return "", migrate.ErrInvalidArgument
	}
	h := sha256.New()
	hashFields(h, "go-migrate/"+domain+"/catalog/v1")
	names := make(map[string]struct{}, len(c.migrations))
	for _, m := range c.migrations {
		pair := c.statements[m.Version]
		if pair.up.Kind != CreateTable || (m.Reversible && (pair.down.Kind != DropTable || pair.down.Name != pair.up.Name)) {
			return "", catalogScopeError(m.Version)
		}
		if _, exists := names[pair.up.Name]; exists {
			return "", catalogScopeError(m.Version)
		}
		names[pair.up.Name] = struct{}{}
		hashFields(h, m.Version, m.UpFile, m.DownFile, m.Checksum, pair.down.CQL)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func selectMigration(c *catalog, state journalState, dir migrate.Direction) (selection, error) {
	if dir != migrate.Up && dir != migrate.Down {
		return selection{}, migrate.ErrInvalidArgument
	}
	if state.Claim != nil {
		return selection{}, unresolved(nil)
	}
	if err := verifyCatalogHistory(c, state); err != nil {
		return selection{}, err
	}
	n := len(state.Applied)
	i := n
	if dir == migrate.Down {
		if n == 0 {
			return selection{}, migrate.ErrNotEnoughApplied
		}
		i--
	}
	if i == len(c.migrations) {
		return selection{}, nil
	}
	m := c.migrations[i]
	pair := c.statements[m.Version]
	s := selection{file: m, create: pair.up, selected: pair.up}
	if dir == migrate.Down {
		if !m.Reversible {
			return selection{}, migrate.ErrIrreversible
		}
		s.selected = pair.down
		s.beforeID = ownedTableID(state, s.create.Name)
	}
	return s, nil
}

func verifyCatalogHistory(c *catalog, state journalState) error {
	for i, applied := range state.Applied {
		if i >= len(c.migrations) || source.Compare(c.migrations[i].Version, applied.Version) > 0 {
			return migrate.ErrMissingMigration
		}
		m := c.migrations[i]
		if m.Version != applied.Version {
			return migrate.ErrOutOfOrder
		}
		if m.Checksum != applied.Checksum {
			return migrate.ErrChecksumMismatch
		}
		if ownedTableID(state, c.statements[m.Version].up.Name) == "" {
			return ErrControlState
		}
	}
	return nil
}

func ownedTableID(state journalState, name string) string {
	i, found := slices.BinarySearchFunc(state.Tables, name, func(t journalTable, key string) int {
		return strings.Compare(t.Name, key)
	})
	if !found {
		return ""
	}
	return state.Tables[i].ID
}

// Length framing also covers filesystem names that contain separators used by
// text formats. Version order comes from the immutable compiled catalog.
func hashFields(h hash.Hash, fields ...string) {
	var size [8]byte
	for _, v := range fields {
		binary.BigEndian.PutUint64(size[:], uint64(len(v)))
		_, _ = h.Write(size[:])
		_, _ = h.Write([]byte(v))
	}
}

func hashPlan(fields ...string) [sha256.Size]byte {
	h := sha256.New()
	hashFields(h, fields...)
	var result [sha256.Size]byte
	h.Sum(result[:0])
	return result
}

func tableIDForPlan(domain, target, catalog string, state journalState, version string) string {
	sum := hashPlan("go-migrate/"+domain+"/table/v1", target, catalog, state.Identity, strconv.FormatInt(state.Revision, 10), version)
	var id gocql.UUID
	copy(id[:], sum[:])
	id[6] = (id[6] & 0x0f) | 0x80 // RFC 9562 application-defined version 8.
	id[8] = (id[8] & 0x3f) | 0x80
	return id.String()
}

func approvedPlan(domain string, p Plan, state journalState, target, catalog, beforeID, beforeFingerprint string) string {
	digest := hashPlan("go-migrate/"+domain+"/plan/v1", target, catalog, state.Identity, strconv.FormatInt(state.Revision, 10), p.Direction.String(), p.Version, p.Checksum, p.CQL, beforeID, beforeFingerprint)
	return hex.EncodeToString(digest[:])
}
