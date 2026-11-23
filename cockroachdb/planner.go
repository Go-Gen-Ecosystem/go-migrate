// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// ErrControlState means the protected native migration journal is inconsistent.
var ErrControlState = errors.New("the CockroachDB migration control state is unavailable or inconsistent")

type objectEvidence struct {
	OID        int64  `json:"oid"`
	Definition string `json:"definition"`
}
type appliedRecord struct {
	Version  string         `json:"version"`
	Checksum string         `json:"checksum"`
	Table    string         `json:"table"`
	Object   objectEvidence `json:"object"`
}
type claimRecord struct {
	Token     string            `json:"token"`
	Phase     string            `json:"phase"`
	Target    string            `json:"target"`
	Epoch     string            `json:"epoch"`
	Version   string            `json:"version"`
	Checksum  string            `json:"checksum"`
	Table     string            `json:"table"`
	SQL       string            `json:"sql"`
	Direction migrate.Direction `json:"direction"`
	Before    objectEvidence    `json:"before"`
	After     objectEvidence    `json:"after"`
}
type journalPayload struct {
	Applied       []appliedRecord `json:"applied"`
	Pending       *claimRecord    `json:"pending,omitempty"`
	ResolvedToken string          `json:"resolved_token,omitempty"`
	Resolution    string          `json:"resolution,omitempty"`
}
type storedState struct {
	Target   string         `json:"target"`
	Epoch    string         `json:"epoch"`
	Revision int64          `json:"revision"`
	Payload  journalPayload `json:"payload"`
}

// Plan contains exactly one next migration, or an empty Version for a no-op Up.
type Plan struct {
	ID, Version, Description, Source, Checksum, Table, SQL string
	Direction                                              migrate.Direction
}

const plannerMaxApplied = 10000

func plannerHex(value string, size int) bool {
	if len(value) != size {
		return false
	}
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func plannerEpoch(value string) bool {
	if len(value) != 36 {
		return false
	}
	nonzero := false
	for i, c := range value {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
		nonzero = nonzero || c != '0'
	}
	return nonzero
}

func plannerVersion(value string) bool {
	return len(value) <= 128 && numericVersion.MatchString(value) && source.Canonical(value) == value
}

func plannerObject(value objectEvidence) bool {
	return value.OID > 0 && plannerHex(value.Definition, 64)
}
func plannerAbsent(value objectEvidence) bool { return value == (objectEvidence{}) }

func validatePayload(p journalPayload) error {
	if len(p.Applied) > plannerMaxApplied {
		return ErrControlState
	}
	if p.ResolvedToken != "" || p.Resolution != "" {
		if !plannerHex(p.ResolvedToken, 32) || p.Resolution != "resumed" && p.Resolution != "cancelled" {
			return ErrControlState
		}
	}
	tables := make(map[string]bool, len(p.Applied))
	objects := make(map[int64]bool, len(p.Applied))
	for i, row := range p.Applied {
		if !plannerVersion(row.Version) || !plannerHex(row.Checksum, 64) || !statementIdentifier(row.Table) || statementProtected(row.Table) || !plannerObject(row.Object) || tables[row.Table] || objects[row.Object.OID] || i > 0 && source.Compare(p.Applied[i-1].Version, row.Version) >= 0 {
			return ErrControlState
		}
		tables[row.Table], objects[row.Object.OID] = true, true
	}
	if p.Pending != nil {
		claim := p.Pending
		if !plannerHex(claim.Token, 32) || claim.Token == p.ResolvedToken || !plannerHex(claim.Target, 64) || !plannerEpoch(claim.Epoch) || !plannerVersion(claim.Version) || !plannerHex(claim.Checksum, 64) || !statementIdentifier(claim.Table) || statementProtected(claim.Table) || claim.Phase != "claimed" && claim.Phase != "executed" || len(claim.SQL) > nativecatalog.MaxFileBytes {
			return ErrControlState
		}
		st, ok := plannerClaimStatement(*claim)
		if !ok {
			return ErrControlState
		}
		switch claim.Direction {
		case migrate.Up:
			if !st.isCreate || len(p.Applied) >= plannerMaxApplied || tables[claim.Table] || !plannerAbsent(claim.Before) || len(p.Applied) > 0 && source.Compare(p.Applied[len(p.Applied)-1].Version, claim.Version) >= 0 {
				return ErrControlState
			}
			digest := sha256.Sum256([]byte(st.canonicalSQL()))
			if claim.Checksum != hex.EncodeToString(digest[:]) {
				return ErrControlState
			}
			if claim.Phase == "claimed" {
				if !plannerAbsent(claim.After) {
					return ErrControlState
				}
			} else if !plannerObject(claim.After) || objects[claim.After.OID] {
				return ErrControlState
			}
		case migrate.Down:
			if st.isCreate || len(p.Applied) == 0 || !plannerAbsent(claim.After) {
				return ErrControlState
			}
			top := p.Applied[len(p.Applied)-1]
			if claim.Version != top.Version || claim.Checksum != top.Checksum || claim.Table != top.Table || claim.Before != top.Object {
				return ErrControlState
			}
		default:
			return ErrControlState
		}
	}
	return nil
}

// A persisted intent must be the exact canonical qualified command, never an
// arbitrary SQL fragment. The only removed prefix is a validated quoted schema.
func plannerClaimStatement(claim claimRecord) (Statement, bool) {
	command := "CREATE TABLE "
	if claim.Direction == migrate.Down {
		command = "DROP TABLE "
	} else if claim.Direction != migrate.Up {
		return Statement{}, false
	}
	if !strings.HasPrefix(claim.SQL, command+`"`) {
		return Statement{}, false
	}
	tail := claim.SQL[len(command)+1:]
	end := strings.IndexByte(tail, '"')
	if end < 0 || !statementIdentifier(tail[:end]) || !strings.HasPrefix(tail[end:], `".`) {
		return Statement{}, false
	}
	schema := tail[:end]
	st, err := compileStatement(command + tail[end+2:])
	if err != nil || st.Table != claim.Table {
		return Statement{}, false
	}
	qualified, err := st.SQL(schema)
	return st, err == nil && qualified == claim.SQL
}

type pendingClaimError struct{}

func (pendingClaimError) Error() string { return "pending CockroachDB claim requires inspection" }
func (pendingClaimError) Unwrap() error { return migrate.ErrDirty }

func validateStoredState(s storedState) error {
	if err := plannerStateIdentity(s); err != nil {
		return err
	}
	if err := validatePayload(s.Payload); err != nil {
		return err
	}
	if c := s.Payload.Pending; c != nil && (c.Target != s.Target || c.Epoch != s.Epoch) {
		return ErrControlState
	}
	return nil
}

func plannerStateIdentity(s storedState) error {
	if !plannerHex(s.Target, 64) || !plannerEpoch(s.Epoch) || s.Revision < 0 {
		return ErrControlState
	}
	return nil
}

func selectStep(cat *Catalog, s storedState, dir migrate.Direction) (*catalogEntry, error) {
	if cat == nil || dir != migrate.Up && dir != migrate.Down {
		return nil, migrate.ErrInvalidArgument
	}
	if err := plannerStateIdentity(s); err != nil {
		return nil, err
	}
	if len(s.Payload.Applied) > plannerMaxApplied {
		return nil, ErrControlState
	}
	if s.Payload.Pending != nil {
		return nil, pendingClaimError{}
	}
	if err := cat.verifyApplied(s.Payload.Applied); err != nil {
		return nil, err
	}
	n := len(s.Payload.Applied)
	if dir == migrate.Down {
		if n == 0 {
			return nil, migrate.ErrNotEnoughApplied
		}
		entry := &cat.entries[n-1]
		if !entry.metadata.Reversible {
			return nil, migrate.ErrIrreversible
		}
		return entry, nil
	}
	if n == len(cat.entries) {
		return nil, nil
	}
	if n >= plannerMaxApplied {
		return nil, ErrControlState
	}
	return &cat.entries[n], nil
}

func (c *Catalog) verifyApplied(rows []appliedRecord) error {
	for i, row := range rows {
		if !plannerObject(row.Object) {
			return ErrControlState
		}
		if err := c.verifyEntry(i, row.Version, row.Checksum, row.Table); err != nil {
			return err
		}
	}
	return nil
}

func (c *Catalog) verifyEntry(i int, version, checksum, table string) error {
	if i >= len(c.entries) || source.Compare(c.entries[i].metadata.Version, version) > 0 {
		return migrate.ErrMissingMigration
	}
	entry := &c.entries[i]
	switch {
	case entry.metadata.Version != version:
		return migrate.ErrOutOfOrder
	case entry.metadata.Checksum != checksum:
		return migrate.ErrChecksumMismatch
	case entry.up.Table != table:
		return ErrControlState
	}
	return nil
}

func buildPlan(entry *catalogEntry, s storedState, dir migrate.Direction, schema string, actual objectEvidence) (Plan, error) {
	if dir != migrate.Up && dir != migrate.Down || !statementIdentifier(schema) {
		return Plan{}, migrate.ErrInvalidArgument
	}
	if err := plannerStateIdentity(s); err != nil {
		return Plan{}, err
	}
	if s.Payload.Pending != nil {
		return Plan{}, pendingClaimError{}
	}
	plan := Plan{Direction: dir}
	if entry == nil {
		if dir != migrate.Up || !plannerAbsent(actual) {
			return Plan{}, migrate.ErrInvalidArgument
		}
	} else {
		m := entry.metadata
		if !plannerVersion(m.Version) || !plannerHex(m.Checksum, 64) || !entry.up.isCreate || !entry.up.valid() {
			return Plan{}, migrate.ErrInvalidArgument
		}
		st := entry.up
		if dir == migrate.Up {
			if len(s.Payload.Applied) >= plannerMaxApplied {
				return Plan{}, ErrControlState
			}
			if !plannerAbsent(actual) {
				return Plan{}, migrate.ErrPlanChanged
			}
			if n := len(s.Payload.Applied); n > 0 && source.Compare(s.Payload.Applied[n-1].Version, m.Version) >= 0 {
				return Plan{}, ErrControlState
			}
		} else {
			if !m.Reversible {
				return Plan{}, migrate.ErrIrreversible
			}
			if len(s.Payload.Applied) == 0 {
				return Plan{}, migrate.ErrNotEnoughApplied
			}
			top := s.Payload.Applied[len(s.Payload.Applied)-1]
			if top.Version != m.Version || top.Checksum != m.Checksum || top.Table != entry.up.Table {
				return Plan{}, ErrControlState
			}
			if !plannerObject(actual) || actual != top.Object {
				return Plan{}, migrate.ErrPlanChanged
			}
			st = entry.down
			if st.isCreate || st.Table != entry.up.Table {
				return Plan{}, migrate.ErrInvalidArgument
			}
		}
		command, err := st.SQL(schema)
		if err != nil {
			return Plan{}, err
		}
		plan.Version, plan.Description, plan.Source, plan.Checksum, plan.Table, plan.SQL = m.Version, m.Description, m.Source, m.Checksum, st.Table, command
	}
	plan.ID = plannerFingerprint(plan, s, schema, actual)
	return plan, nil
}

func plannerFingerprint(plan Plan, s storedState, schema string, actual objectEvidence) string {
	h := plannerHasher{hash: sha256.New()}
	h.fields("go-migrate/cockroachdb/plan/v1", s.Target, s.Epoch, strconv.FormatInt(s.Revision, 10), schema, plan.Direction.String(), plan.Version, plan.Description, plan.Source, plan.Checksum, plan.Table, plan.SQL, strconv.FormatInt(actual.OID, 10), actual.Definition, s.Payload.ResolvedToken, s.Payload.Resolution, strconv.Itoa(len(s.Payload.Applied)))
	for _, row := range s.Payload.Applied {
		h.fields(row.Version, row.Checksum, row.Table, strconv.FormatInt(row.Object.OID, 10), row.Object.Definition)
	}
	return hex.EncodeToString(h.hash.Sum(nil))
}

type plannerHasher struct {
	hash   hash.Hash
	size   [8]byte
	buffer [256]byte
}

// One bounded buffer avoids a fresh []byte allocation per historical string.
func (h *plannerHasher) fields(fields ...string) {
	for _, field := range fields {
		binary.BigEndian.PutUint64(h.size[:], uint64(len(field)))
		_, _ = h.hash.Write(h.size[:])
		for len(field) > 0 {
			n := copy(h.buffer[:], field)
			_, _ = h.hash.Write(h.buffer[:n])
			field = field[n:]
		}
	}
}
