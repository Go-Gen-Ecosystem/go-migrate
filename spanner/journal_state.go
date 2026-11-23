// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
	"github.com/go-gen-ecosystem/go-migrate/internal/spannername"
)

var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var epochPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

type journalPayload struct {
	Format      int            `json:"format"`
	Target      string         `json:"target"`
	Incarnation string         `json:"incarnation"`
	Applied     []installation `json:"applied"`
	Pending     *claimRecord   `json:"pending,omitempty"`
	LastPlanID  string         `json:"last_plan_id,omitempty"`
}
type installation struct {
	Version   string        `json:"version"`
	Checksum  string        `json:"checksum"`
	Table     string        `json:"table"`
	CreateSQL string        `json:"create_sql"`
	Marker    string        `json:"marker"`
	Warning   string        `json:"warning"`
	Mode      OwnershipMode `json:"mode"`
	Revision  int64         `json:"revision"`
	PlanID    string        `json:"plan_id"`
}
type claimRecord struct {
	Plan              Plan   `json:"plan"`
	OperationID       string `json:"operation_id"`
	Marker            string `json:"marker"`
	ExpectedCreateSQL string `json:"expected_create_sql"`
}

func targetIdentity(s serviceSnapshot, database string) (string, error) {
	if s.Database != database || !spannername.ValidDatabase(database) || !boundedText(s.Endpoint, 4096) || strings.TrimSpace(s.Endpoint) != s.Endpoint {
		return "", migrate.ErrApprovalTarget
	}
	if s.Incarnation != "" && !protoTimestamp.MatchString(s.Incarnation) {
		return "", migrate.ErrApprovalTarget
	}
	return fieldhash.Sum("go-migrate/spanner/service-target/v1", s.Database, s.Endpoint, s.Incarnation), nil
}
func boundTarget(base, epoch string) string {
	return fieldhash.Sum("go-migrate/spanner/journal-target/v1", base, epoch)
}
func operationFor(id string) string { return "gomigrate_" + id }
func boundedText(v string, limit int) bool {
	return len(v) > 0 && len(v) <= limit && utf8.ValidString(v) && !strings.ContainsRune(v, 0)
}
func validVersion(v string) bool {
	return len(v) <= 128 && numericVersion.MatchString(v) && source.Canonical(v) == v
}
func checksumSQL(sql string) string { h := sha256.Sum256([]byte(sql)); return hex.EncodeToString(h[:]) }

func validateDefinition(table, sql, marker, checksum string, mode OwnershipMode) error {
	if !validName(table) || protectedTable(table) || !boundedText(sql, 128<<10) || !digestPattern.MatchString(checksum) || mode.warning() == "" || mode == Marked && !markerName.MatchString(marker) || mode == PreserveDDL && marker != "" {
		return ErrControlState
	}
	statement, err := tableDefinition(sql, marker)
	if err != nil || !statement.isCreate || statement.Table != table || checksumSQL(statement.canonicalSQL()) != checksum {
		return ErrControlState
	}
	return nil
}
func validatePayload(p journalPayload) error {
	if p.Format != 1 || !digestPattern.MatchString(p.Target) || p.Applied == nil || len(p.Applied) > maxApplied || p.LastPlanID != "" && !digestPattern.MatchString(p.LastPlanID) {
		return ErrControlState
	}
	tables := make(map[string]bool, len(p.Applied))
	for i, entry := range p.Applied {
		if !validVersion(entry.Version) || entry.Revision < 0 || !digestPattern.MatchString(entry.PlanID) || !boundedText(entry.Warning, 4096) || i > 0 && (source.Compare(p.Applied[i-1].Version, entry.Version) >= 0 || p.Applied[i-1].Revision >= entry.Revision) {
			return ErrControlState
		}
		table := strings.ToLower(entry.Table)
		if tables[table] {
			return ErrControlState
		}
		tables[table] = true
		if err := validateDefinition(entry.Table, entry.CreateSQL, entry.Marker, entry.Checksum, entry.Mode); err != nil {
			return err
		}
	}
	return validateClaim(p)
}

func validateClaim(p journalPayload) error {
	if p.Pending == nil {
		return nil
	}
	c := p.Pending
	plan := c.Plan
	if !digestPattern.MatchString(plan.ID) || c.OperationID != operationFor(plan.ID) || !validVersion(plan.Version) || !boundedText(plan.Description, 4096) || !boundedText(plan.Source, 16384) || !boundedText(plan.Warning, 4096) || !digestPattern.MatchString(plan.Target) || plan.Revision < 0 || plan.Revision > math.MaxInt64-2 || plan.Direction != migrate.Up && plan.Direction != migrate.Down || !boundedText(plan.SQL, 128<<10) {
		return ErrControlState
	}
	if err := validateDefinition(plan.Table, c.ExpectedCreateSQL, c.Marker, plan.Checksum, plan.Mode); err != nil {
		return err
	}
	if plan.Direction == migrate.Up {
		if len(p.Applied) >= maxApplied || hasInstallation(p.Applied, plan.Table) || len(p.Applied) > 0 && source.Compare(p.Applied[len(p.Applied)-1].Version, plan.Version) >= 0 || plan.SQL != c.ExpectedCreateSQL || plan.Mode == PreserveDDL && plan.Reversible {
			return ErrControlState
		}
	} else {
		if len(p.Applied) == 0 || plan.Mode != Marked || !plan.Reversible {
			return ErrControlState
		}
		last := p.Applied[len(p.Applied)-1]
		if last.Version != plan.Version || last.Checksum != plan.Checksum || last.Table != plan.Table || last.Mode != plan.Mode || last.Marker != c.Marker || last.CreateSQL != c.ExpectedCreateSQL || last.Warning != plan.Warning {
			return ErrControlState
		}
		drop, err := compileStatement(plan.SQL)
		if err != nil || drop.isCreate || drop.Table != plan.Table {
			return ErrControlState
		}
	}
	return nil
}
func encodePayload(p journalPayload) ([]byte, error) {
	if err := validatePayload(p); err != nil {
		return nil, err
	}
	return marshalPayload(p)
}

func marshalPayload(p journalPayload) ([]byte, error) {
	raw, err := json.Marshal(p)
	if err != nil || len(raw) > maxJournalBytes {
		return nil, ErrControlState
	}
	return raw, nil
}
func readPayload(state storedState, target, incarnation string) (journalPayload, error) {
	var p journalPayload
	if !epochPattern.MatchString(state.Epoch) || state.Generation < 0 || len(state.Payload) == 0 || len(state.Payload) > maxJournalBytes {
		return p, ErrControlState
	}
	decoder := json.NewDecoder(bytes.NewReader(state.Payload))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&p) != nil {
		return journalPayload{}, ErrControlState
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return journalPayload{}, ErrControlState
	}
	if err := validatePayload(p); err != nil {
		return journalPayload{}, err
	}
	canonical, err := marshalPayload(p)
	// Own writes are normalized JSON strings. Equality also rejects duplicate
	// fields, noncanonical aliases, trailing data and partially edited images.
	if err != nil || !bytes.Equal(canonical, state.Payload) {
		return journalPayload{}, ErrControlState
	}
	if p.Target != target || p.Incarnation != incarnation {
		return journalPayload{}, migrate.ErrApprovalTarget
	}
	bound := boundTarget(target, state.Epoch)
	for _, entry := range p.Applied {
		if entry.Revision >= state.Generation || entry.Mode == Marked && entry.Marker != markerFor(bound, state.Epoch, entry.Revision, entry.Version, entry.Checksum) {
			return journalPayload{}, ErrControlState
		}
	}
	if c := p.Pending; c != nil {
		if c.Plan.Target != bound || c.Plan.Revision+1 != state.Generation || c.Plan.Mode == Marked && c.Plan.Direction == migrate.Up && c.Marker != markerFor(bound, state.Epoch, c.Plan.Revision, c.Plan.Version, c.Plan.Checksum) {
			return journalPayload{}, ErrControlState
		}
		prior := p
		prior.Pending = nil
		before, _ := json.Marshal(prior)
		if c.Plan.ID != planFingerprint(c.Plan, state.Epoch, before) {
			return journalPayload{}, ErrControlState
		}
	}
	return p, nil
}

func hasInstallation(entries []installation, table string) bool {
	for _, entry := range entries {
		if strings.EqualFold(entry.Table, table) {
			return true
		}
	}
	return false
}
