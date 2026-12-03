// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

const eventPageSize = 32
const maxEventBytes = 8 << 10

var errJournal = errors.New("rqlite journal is missing, malformed or changed")

// ErrReceiptUnavailable means no receipt could be established in the expected
// current binding. Absence is inconclusive and never establishes rollback.
var ErrReceiptUnavailable = errors.New("rqlite receipt unavailable; absence does not establish rollback")

type journalAnchor struct {
	Binding  Binding
	Epoch    string
	Revision int64
	Head     string
}

type eventRecord struct {
	Sequence       int64             `json:"sequence"`
	Binding        Binding           `json:"binding"`
	Version        string            `json:"version"`
	Description    string            `json:"description"`
	Source         string            `json:"source"`
	Checksum       string            `json:"checksum"`
	Table          string            `json:"table"`
	Direction      migrate.Direction `json:"direction"`
	CreateRevision int64             `json:"create_revision"`
	Marked         bool              `json:"marked"`
	SQLHash        string            `json:"sql_hash"`
	PlanID         string            `json:"plan_id"`
}

type journalState struct {
	journalAnchor
	Applied []eventRecord
	Receipt *eventRecord
}

func eventSchema(epoch string) string {
	return `CREATE TABLE "gomigrate_events" ("seq" INTEGER NOT NULL PRIMARY KEY CHECK ("seq" > 0), "payload" TEXT NOT NULL, "hash" TEXT NOT NULL, CONSTRAINT "gm_journal_` + epoch + `" CHECK (length("hash") = 64))`
}

func genesis(binding Binding, epoch string) string {
	return fieldhash.Sum("go-migrate/rqlite/journal/v1", binding.Target.DeploymentID, binding.Instance, binding.Endpoint, epoch)
}

func chainHash(previous, payload string) string {
	return fieldhash.Sum("go-migrate/rqlite/event/v1", previous, payload)
}

const exactBindingPredicate = `(SELECT count(*) FROM main.gomigrate_target) = 1 AND EXISTS (SELECT 1 FROM main.gomigrate_target WHERE singleton = 1 AND deployment_id = ? AND restore_generation = ? AND instance = ? AND endpoint = ? AND revision = ?)`
const exactEventsPredicate = `(SELECT count(*) FROM main.sqlite_schema WHERE name = 'gomigrate_events' COLLATE NOCASE OR tbl_name = 'gomigrate_events' COLLATE NOCASE) = 1 AND EXISTS (SELECT 1 FROM main.sqlite_schema WHERE name = 'gomigrate_events' AND tbl_name = 'gomigrate_events' AND type = 'table' AND sql = ?)`
const emptyTempPredicate = `NOT EXISTS (SELECT 1 FROM temp.sqlite_schema)`

func bindingArgs(binding Binding) []any {
	return []any{binding.Target.DeploymentID, binding.Target.RestoreGeneration, binding.Instance, binding.Endpoint, binding.Revision}
}

func assertSQL(predicate string, args ...any) []any {
	return append([]any{`SELECT CASE WHEN ` + predicate + ` THEN 1 ELSE abs(-9223372036854775808) END`}, args...)
}

func (r *Runner) anchor(ctx context.Context) (journalAnchor, error) {
	binding, err := r.client.InspectBinding(ctx, r.target)
	if err != nil {
		return journalAnchor{}, err
	}
	query := `SELECT journal_epoch, journal_revision, journal_head FROM main.gomigrate_target WHERE singleton = 1 AND ` + exactBindingPredicate + ` AND ` + bindingSchemaPredicate
	args := append([]any{query}, bindingArgs(binding)...)
	args = append(args, bindingSchemaV2SQL, bindingSchemaV2SQL)
	results, err := r.client.request(ctx, [][]any{args}, false)
	if err != nil {
		return journalAnchor{}, errors.Join(errJournal, err)
	}
	rows, err := queryValues(results[0], []string{"journal_epoch", "journal_revision", "journal_head"}, []string{"text", "integer", "text"})
	if err != nil || len(rows) != 1 {
		return journalAnchor{}, errJournal
	}
	out := journalAnchor{Binding: binding}
	if !decodeFields(rows[0], &out.Epoch, &out.Revision, &out.Head) || !targetHex(out.Epoch) || !targetHex(out.Head) || out.Revision < 0 {
		return journalAnchor{}, errJournal
	}
	return out, nil
}

func decodeFields(row []json.RawMessage, fields ...any) bool {
	if len(row) != len(fields) {
		return false
	}
	for i := range fields {
		if bytes.Equal(bytes.TrimSpace(row[i]), []byte("null")) || json.Unmarshal(row[i], fields[i]) != nil {
			return false
		}
	}
	return true
}

// readState streams bounded pages against one captured anchor. It retains only
// the applied stack and one requested receipt; there is no operation-count cap.
// A final strong anchor check rejects concurrent appends or external rotation.
func (r *Runner) readState(ctx context.Context, receiptID string) (journalState, error) {
	anchor, err := r.anchor(ctx)
	if err != nil {
		return journalState{}, err
	}
	objects, err := r.client.request(ctx, [][]any{{`SELECT type, sql FROM main.sqlite_schema WHERE name = 'gomigrate_events' COLLATE NOCASE OR tbl_name = 'gomigrate_events' COLLATE NOCASE`}}, false)
	if err != nil {
		return journalState{}, err
	}
	rows, err := queryValues(objects[0], []string{"type", "sql"}, []string{"text", "text"})
	var kind, schema string
	if err != nil || len(rows) != 1 || !decodeFields(rows[0], &kind, &schema) || kind != "table" || schema != eventSchema(anchor.Epoch) {
		return journalState{}, errJournal
	}
	state := journalState{journalAnchor: anchor}
	head := genesis(anchor.Binding, anchor.Epoch)
	liveTables := make(map[string]bool)
	var previousBinding Binding
	var seq int64
	// Bound each page by UTF-8 bytes before JSON encodes the payload again.
	// Limiting the inner query bounds the window calculation to one page.
	for seq < anchor.Revision {
		results, err := r.client.request(ctx, [][]any{{`WITH page AS (
	SELECT seq, payload, hash FROM main.gomigrate_events
	WHERE seq > ? AND seq <= ? ORDER BY seq LIMIT ?
), sizes AS (
	SELECT seq, payload, hash,
		sum(length(CAST(payload AS BLOB)) + 256) OVER (ORDER BY seq) AS used
	FROM page
)
SELECT seq, payload, hash FROM sizes WHERE used <= ? ORDER BY seq`, seq, anchor.Revision, eventPageSize, (maxInspectionBody - 4096) / 2}}, false)
		if err != nil {
			return journalState{}, err
		}
		rows, err := queryValues(results[0], []string{"seq", "payload", "hash"}, []string{"integer", "text", "text"})
		if err != nil || len(rows) == 0 || len(rows) > eventPageSize {
			return journalState{}, errJournal
		}
		for _, row := range rows {
			var n int64
			var payload, hash string
			if !decodeFields(row, &n, &payload, &hash) || n != seq+1 || len(payload) > maxEventBytes || !uniqueJSON([]byte(payload)) || !targetHex(hash) || hash != chainHash(head, payload) {
				return journalState{}, errJournal
			}
			var event eventRecord
			decoder := json.NewDecoder(strings.NewReader(payload))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&event) != nil || !validEvent(event, state.journalAnchor, n, head) ||
				!orderedBindings(previousBinding, event.Binding) || !orderedBindings(event.Binding, state.Binding) {
				return journalState{}, errJournal
			}
			if event.Direction == migrate.Up {
				if len(state.Applied) != 0 && source.Compare(state.Applied[len(state.Applied)-1].Version, event.Version) >= 0 {
					return journalState{}, errJournal
				}
				if liveTables[event.Table] {
					return journalState{}, errJournal
				}
				liveTables[event.Table] = true
				state.Applied = append(state.Applied, event)
			} else {
				if len(state.Applied) == 0 || !sameCreatedTable(state.Applied[len(state.Applied)-1], event) {
					return journalState{}, errJournal
				}
				delete(liveTables, event.Table)
				state.Applied[len(state.Applied)-1] = eventRecord{}
				state.Applied = state.Applied[:len(state.Applied)-1]
			}
			if event.PlanID == receiptID {
				if state.Receipt != nil {
					return journalState{}, errJournal
				}
				copy := event
				state.Receipt = &copy
			}
			seq, head = n, hash
			previousBinding = event.Binding
		}
	}
	if seq != anchor.Revision || head != anchor.Head {
		return journalState{}, errJournal
	}
	// Detect extra history, including a row in a supposedly empty journal.
	results, err := r.client.request(ctx, [][]any{{`SELECT seq FROM main.gomigrate_events WHERE seq > ? ORDER BY seq LIMIT 1`, anchor.Revision}}, false)
	if err != nil {
		return journalState{}, err
	}
	extra, err := queryValues(results[0], []string{"seq"}, []string{"integer"})
	if err != nil || len(extra) != 0 {
		return journalState{}, errJournal
	}
	final, err := r.anchor(ctx)
	if err != nil {
		return journalState{}, err
	}
	if final != anchor {
		return journalState{}, migrate.ErrPlanChanged
	}
	return state, nil
}

func sameCreatedTable(up, down eventRecord) bool {
	return up.Version == down.Version && up.Checksum == down.Checksum && up.Table == down.Table && up.CreateRevision == down.CreateRevision && up.Marked == down.Marked
}

// A revision belongs to exactly one generation. Revision zero is the
// predecessor used when reading the first event.
func orderedBindings(earlier, later Binding) bool {
	return earlier.Revision < later.Revision || earlier == later
}

func validEvent(e eventRecord, anchor journalAnchor, seq int64, previous string) bool {
	b := e.Binding
	sameDeployment := b.Target.DeploymentID == anchor.Binding.Target.DeploymentID &&
		b.Instance == anchor.Binding.Instance && b.Endpoint == anchor.Binding.Endpoint
	validStep := e.Direction == migrate.Up && e.CreateRevision == seq ||
		e.Direction == migrate.Down && e.Marked && e.CreateRevision > 0 && e.CreateRevision < seq
	return e.Sequence == seq && validStep && sameDeployment && b.Revision >= 1 && validTarget(b.Target) &&
		len(e.Version) <= 128 && numericVersion.MatchString(e.Version) && source.Canonical(e.Version) == e.Version &&
		validIdentifier(e.Table) && !protectedName(e.Table) && targetHex(e.Checksum) && targetHex(e.SQLHash) &&
		e.PlanID == eventPlanID(e, anchor.Epoch, seq-1, previous)
}

func eventPlanID(e eventRecord, epoch string, revision int64, head string) string {
	return fieldhash.Sum("go-migrate/rqlite/plan/v1", e.Binding.Target.DeploymentID, e.Binding.Target.RestoreGeneration, e.Binding.Instance, e.Binding.Endpoint, strconv.FormatInt(e.Binding.Revision, 10), epoch, strconv.FormatInt(revision, 10), head, e.Version, e.Description, e.Source, e.Checksum, e.Table, e.Direction.String(), strconv.FormatInt(e.CreateRevision, 10), strconv.FormatBool(e.Marked), e.SQLHash)
}

func (s journalState) transactionGuards() [][]any {
	args := make([]any, 0, 14)
	args = append(args, bindingSchemaV2SQL, bindingSchemaV2SQL)
	args = append(args, bindingArgs(s.Binding)...)
	args = append(args, eventSchema(s.Epoch), s.Epoch, s.Revision, s.Head, s.Revision, s.Revision, s.Head)
	predicate := bindingSchemaPredicate + ` AND ` + exactBindingPredicate + ` AND ` + exactEventsPredicate + ` AND ` + emptyTempPredicate + ` AND EXISTS (SELECT 1 FROM main.gomigrate_target WHERE singleton = 1 AND journal_epoch = ? AND journal_revision = ? AND journal_head = ?) AND (SELECT count(*) FROM main.gomigrate_events) = ? AND COALESCE((SELECT hash FROM main.gomigrate_events WHERE seq = ?), ?) = (SELECT journal_head FROM main.gomigrate_target WHERE singleton = 1)`
	return [][]any{assertSQL(predicate, args...)}
}

func eventPayload(event eventRecord) (string, error) {
	data, err := json.Marshal(event)
	// Reserve room on Up for a later Down's wider numeric revision fields.
	limit := maxEventBytes
	if event.Direction == migrate.Up {
		limit -= 256
	}
	if err != nil || len(data) > limit {
		return "", fmt.Errorf("rqlite event metadata exceeds the bounded journal payload: %w", migrate.ErrInvalidArgument)
	}
	return string(data), nil
}
