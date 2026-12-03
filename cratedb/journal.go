// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cratedb

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/pgwirename"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// ErrControlState means the protected native journal is missing or inconsistent.
var ErrControlState = errors.New("the CrateDB migration control state is unavailable or inconsistent")

const (
	maxJournalBytes = 8 << 20
	maxApplied      = 10000
)

type tableIdentity struct {
	StorageID   StoragePartitionID `json:"storage_id"`
	Fingerprint string             `json:"fingerprint"`
	Marker      string             `json:"marker"`
}
type appliedRecord struct {
	Version     string         `json:"version"`
	Description string         `json:"description"`
	Source      string         `json:"source"`
	Checksum    string         `json:"checksum"`
	Table       string         `json:"table"`
	Columns     journalColumns `json:"columns"`
	PrimaryKey  string         `json:"primary_key"`
	Marker      string         `json:"marker"`
	Revision    int64          `json:"revision"`
	Object      tableIdentity  `json:"object"`
}
type claimRecord struct {
	Token       string             `json:"token"`
	PlanID      string             `json:"plan_id"`
	Target      string             `json:"target"`
	Epoch       string             `json:"epoch"`
	ControlID   StoragePartitionID `json:"control_id"`
	SeqNo       int64              `json:"seq_no"`
	PrimaryTerm int64              `json:"primary_term"`
	Revision    int64              `json:"revision"`
	Schema      string             `json:"schema"`
	Direction   migrate.Direction  `json:"direction"`
	Migration   appliedRecord      `json:"migration"`
	SQL         string             `json:"sql"`
	Description string             `json:"description"`
	Source      string             `json:"source"`
	Before      tableIdentity      `json:"before"`
}
type journalPayload struct {
	Format    int          `json:"format"`
	Applied   journalRows  `json:"applied"`
	Pending   *claimRecord `json:"pending,omitempty"`
	LastToken string       `json:"last_token,omitempty"`
}
type storedState struct {
	Target, Epoch      string
	ControlID          StoragePartitionID
	SeqNo, PrimaryTerm int64
	Revision           int64
	Payload            journalPayload
}

func journalHex(v string, n int) bool {
	if len(v) != n {
		return false
	}
	for i := range len(v) {
		if (v[i] < '0' || v[i] > '9') && (v[i] < 'a' || v[i] > 'f') {
			return false
		}
	}
	return true
}
func validVersion(v string) bool {
	return len(v) <= 128 && numericVersion.MatchString(v) && source.Canonical(v) == v
}

func validMarker(v string) bool {
	return strings.HasPrefix(v, "gm_own_") && journalHex(strings.TrimPrefix(v, "gm_own_"), 40)
}
func validIdentity(o tableIdentity) bool {
	return opaqueID(string(o.StorageID)) && journalHex(o.Fingerprint, 64) && validMarker(o.Marker)
}
func recordStatement(row appliedRecord) Statement {
	return Statement{Table: row.Table, Columns: row.Columns, PrimaryKey: row.PrimaryKey, isCreate: true}
}
func checksumStatement(s Statement) string {
	sum := sha256.Sum256([]byte(s.canonicalSQL()))
	return hex.EncodeToString(sum[:])
}
func recordDefinition(row appliedRecord) bool {
	st := recordStatement(row)
	return validVersion(row.Version) && boundedText(row.Description, 4096) && boundedText(row.Source, 16384) && journalHex(row.Checksum, 64) && validMarker(row.Marker) && row.Revision >= 0 && st.valid() && checksumStatement(st) == row.Checksum
}

func validatePayload(p journalPayload) error {
	if p.Format != 1 || p.Applied == nil || len(p.Applied) > maxApplied || p.LastToken != "" && !journalHex(p.LastToken, 32) {
		return ErrControlState
	}
	tables := make(map[string]bool, len(p.Applied))
	storageIDs := make(map[StoragePartitionID]bool, len(p.Applied))
	for i, row := range p.Applied {
		if !recordDefinition(row) || !validIdentity(row.Object) || row.Object.Marker != row.Marker || tables[row.Table] || storageIDs[row.Object.StorageID] || i > 0 && (source.Compare(p.Applied[i-1].Version, row.Version) >= 0 || p.Applied[i-1].Revision >= row.Revision) {
			return ErrControlState
		}
		tables[row.Table] = true
		storageIDs[row.Object.StorageID] = true
	}
	c := p.Pending
	if c == nil {
		return nil
	}
	if !journalHex(c.Token, 32) || c.Token == p.LastToken || !journalHex(c.PlanID, 64) || !journalHex(c.Target, 64) || !journalHex(c.Epoch, 32) || !opaqueID(string(c.ControlID)) || c.SeqNo < 0 || c.PrimaryTerm < 1 || c.Revision < 0 || c.Revision >= math.MaxInt64-1 || !validSchema(c.Schema) || !recordDefinition(c.Migration) || !boundedText(c.Description, 4096) || !boundedText(c.Source, 16384) {
		return ErrControlState
	}
	switch c.Direction {
	case migrate.Up:
		if len(p.Applied) >= maxApplied || tables[c.Migration.Table] || c.Before != (tableIdentity{}) || c.Migration.Object != (tableIdentity{}) || c.Migration.Revision != c.Revision || len(p.Applied) > 0 && source.Compare(p.Applied[len(p.Applied)-1].Version, c.Migration.Version) >= 0 {
			return ErrControlState
		}
	case migrate.Down:
		if len(p.Applied) == 0 {
			return ErrControlState
		}
		top := p.Applied[len(p.Applied)-1]
		if !sameRecord(c.Migration, top) || c.Before != top.Object {
			return ErrControlState
		}
	default:
		return ErrControlState
	}
	sql, err := claimSQL(*c)
	if err != nil || c.SQL != sql {
		return ErrControlState
	}
	return nil
}
func sameRecord(a, b appliedRecord) bool {
	// All fields other than the immutable definition fit a comparable value.
	if a.Version != b.Version || a.Description != b.Description || a.Source != b.Source || a.Checksum != b.Checksum || a.Table != b.Table || a.PrimaryKey != b.PrimaryKey || a.Marker != b.Marker || a.Revision != b.Revision || a.Object != b.Object || len(a.Columns) != len(b.Columns) {
		return false
	}
	for i := range a.Columns {
		if a.Columns[i] != b.Columns[i] {
			return false
		}
	}
	return true
}
func validateStoredState(s storedState) error {
	if !journalHex(s.Target, 64) || !journalHex(s.Epoch, 32) || s.Epoch == strings.Repeat("0", 32) || !opaqueID(string(s.ControlID)) || s.SeqNo < 0 || s.PrimaryTerm < 1 || s.Revision < 0 {
		return ErrControlState
	}
	if err := validatePayload(s.Payload); err != nil {
		return err
	}
	for _, row := range s.Payload.Applied {
		if row.Revision >= s.Revision || row.Marker != markerFor(s, row.Revision, row.Version, row.Checksum) {
			return ErrControlState
		}
	}
	if c := s.Payload.Pending; c != nil {
		if c.Target != s.Target || c.Epoch != s.Epoch || c.ControlID != s.ControlID || c.Revision+1 != s.Revision || c.SeqNo >= s.SeqNo || c.PrimaryTerm > s.PrimaryTerm {
			return ErrControlState
		}
		if c.Direction == migrate.Up && c.Migration.Marker != markerFor(s, c.Revision, c.Migration.Version, c.Migration.Checksum) {
			return ErrControlState
		}
		fingerprintRow := c.Migration
		fingerprintRow.Description, fingerprintRow.Source = c.Description, c.Source
		approved := s
		approved.SeqNo, approved.PrimaryTerm = c.SeqNo, c.PrimaryTerm
		if planFingerprint(approved, c.Revision, c.Direction, fingerprintRow, c.SQL, c.Before) != c.PlanID {
			return ErrControlState
		}
	}
	return nil
}
func validateJournalScope(s storedState, schema string) error {
	if err := validateStoredState(s); err != nil {
		return err
	}
	if !validSchema(schema) || s.Payload.Pending != nil && s.Payload.Pending.Schema != schema {
		return ErrControlState
	}
	return nil
}
func markerFor(s storedState, revision int64, version, checksum string) string {
	return "gm_own_" + fieldhash.Sum("go-migrate/cratedb/installation/v1", s.Target, s.Epoch, string(s.ControlID), strconv.FormatInt(revision, 10), version, checksum)[:40]
}
func claimSQL(c claimRecord) (string, error) {
	if c.Direction == migrate.Up {
		s := recordStatement(c.Migration)
		if !s.valid() || !validMarker(c.Migration.Marker) || !validSchema(c.Schema) {
			return "", ErrControlState
		}
		return s.definition().RenderWithConstraint(`"`+c.Schema+`".`, nil, c.Migration.Marker), nil
	}
	return (Statement{Table: c.Migration.Table}).SQL(c.Schema)
}
func encodeJournal(p journalPayload) ([]byte, error) {
	if err := validatePayload(p); err != nil {
		return nil, err
	}
	return marshalJournal(p)
}
func marshalJournal(p journalPayload) ([]byte, error) {
	raw, err := json.Marshal(p)
	if err != nil || len(raw) > maxJournalBytes {
		return nil, ErrControlState
	}
	return raw, nil
}
func decodeJournal(raw []byte) (journalPayload, error) {
	if len(raw) == 0 || len(raw) > maxJournalBytes {
		return journalPayload{}, ErrControlState
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var p journalPayload
	if d.Decode(&p) != nil {
		return journalPayload{}, ErrControlState
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return journalPayload{}, ErrControlState
	}
	encoded, err := encodeJournal(p)
	if err != nil || !bytes.Equal(raw, encoded) {
		return journalPayload{}, ErrControlState
	}
	return p, nil
}

// Streaming limits apply before retaining rows or columns, rather than after
// encoding/json has expanded a tiny corrupt JSON array into millions of values.
type journalRows []appliedRecord
type journalColumns []Column

func (rows *journalRows) UnmarshalJSON(data []byte) error {
	values, err := decodeBoundedRows[appliedRecord](data, maxApplied, func(row appliedRecord) bool { return recordDefinition(row) && validIdentity(row.Object) })
	*rows = values
	return err
}
func (columns *journalColumns) UnmarshalJSON(data []byte) error {
	values, err := decodeBoundedRows[Column](data, 256, func(c Column) bool {
		return pgwirename.ValidIdentifier(c.Name) && !statementProtected(c.Name) && statementType(c.Type)
	})
	*columns = values
	return err
}
func decodeBoundedRows[T any](data []byte, limit int, valid func(T) bool) ([]T, error) {
	if bytes.Equal(data, []byte("null")) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	start, err := decoder.Token()
	if err != nil || start != json.Delim('[') {
		return nil, ErrControlState
	}
	out := make([]T, 0)
	for decoder.More() {
		if len(out) >= limit {
			return nil, ErrControlState
		}
		var value T
		if decoder.Decode(&value) != nil || !valid(value) {
			return nil, ErrControlState
		}
		out = append(out, value)
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim(']') {
		return nil, ErrControlState
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return nil, ErrControlState
	}
	return out, nil
}
