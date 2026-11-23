// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func (s storage) initialize(ctx context.Context) error {
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		r, err := s.relation(ctx, tx, controlTable)
		if err != nil {
			return err
		}
		if r.oid == 0 {
			// Check the selected namespace before creating anything. CREATE and
			// the server-generated genesis UUID commit in the same transaction.
			if _, err := s.target(ctx, tx, 1); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, s.createControlSQL()); err != nil {
				return err
			}
			data, err := json.Marshal(journalPayload{})
			if err != nil {
				return ErrControlState
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO `+s.qualified(controlTable)+` (singleton, epoch, revision, payload) VALUES (true, pg_catalog.gen_random_uuid(), 0, $1::JSONB)`, string(data)); err != nil {
				return err
			}
		}
		_, err = s.load(ctx, tx, false)
		return err
	})
	if err == nil || ctx == nil || ctx.Err() != nil {
		return err
	}
	// A concurrent explicit initializer may have won CREATE. Reconcile by
	// observation only: never retry CREATE, insert into an old table or replay
	// a partially observed bootstrap.
	code := storageSQLState(err)
	if code != "42P07" && code != "40001" && !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		return err
	}
	observed := s.transaction(ctx, func(tx *sql.Tx) error { _, e := s.load(ctx, tx, false); return e })
	if observed == nil {
		return nil
	}
	return err
}

func (s storage) load(ctx context.Context, tx *sql.Tx, forUpdate bool) (storedState, error) {
	var state storedState
	if tx == nil || !userSchema(s.schema) {
		return state, migrate.ErrInvalidArgument
	}
	r, err := s.relation(ctx, tx, controlTable)
	if err != nil {
		return state, err
	}
	if r.oid == 0 {
		return state, errors.Join(ErrControlState, migrate.ErrApprovalTarget)
	}
	if err := s.controlShape(ctx, tx, r); err != nil {
		return state, err
	}
	state.Target, err = s.target(ctx, tx, r.oid)
	if err != nil {
		return storedState{}, err
	}
	query := `SELECT singleton, epoch::STRING, revision,
 CASE WHEN pg_catalog.octet_length(payload::STRING) <= 8388608 THEN payload::STRING ELSE NULL END
 FROM ` + s.qualified(controlTable) + ` LIMIT 2`
	if forUpdate {
		query += ` FOR UPDATE`
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return storedState{}, storageError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return storedState{}, storageError(ctx, err)
		}
		return storedState{}, ErrControlState
	}
	var singleton bool
	var raw sql.NullString
	if err := rows.Scan(&singleton, &state.Epoch, &state.Revision, &raw); err != nil {
		return storedState{}, storageError(ctx, err)
	}
	if !singleton || !raw.Valid || len(raw.String) > maxJournalBytes || rows.Next() {
		return storedState{}, ErrControlState
	}
	if err := rows.Err(); err != nil {
		return storedState{}, storageError(ctx, err)
	}
	state.Payload, err = decodeStoragePayload(raw.String)
	if err != nil {
		return storedState{}, err
	}
	if err := validateStoredState(state); err != nil {
		return storedState{}, err
	}
	if !s.payloadScope(state.Payload) {
		return storedState{}, ErrControlState
	}
	return state, nil
}

func (s storage) payloadScope(payload journalPayload) bool {
	p := payload.Pending
	if p == nil {
		return true
	}
	if p.Direction == migrate.Up {
		return strings.HasPrefix(p.SQL, `CREATE TABLE `+s.qualified(p.Table)+` (`)
	}
	return p.Direction == migrate.Down && p.SQL == `DROP TABLE `+s.qualified(p.Table)
}

func (s storage) save(ctx context.Context, tx *sql.Tx, state storedState, payload journalPayload) error {
	next := state
	next.Payload = payload
	if err := validateStoredState(next); err != nil {
		return err
	}
	if !s.payloadScope(payload) {
		return ErrControlState
	}
	data, err := json.Marshal(payload)
	if err != nil || len(data) > maxJournalBytes {
		return ErrControlState
	}
	return s.compare(ctx, tx, state, string(data))
}

func (s storage) fence(ctx context.Context, tx *sql.Tx, state storedState) error {
	return s.compare(ctx, tx, state, "")
}

func (s storage) compare(ctx context.Context, tx *sql.Tx, state storedState, payload string) error {
	if tx == nil || !userSchema(s.schema) || !plannerEpoch(state.Epoch) || !plannerHex(state.Target, 64) || state.Revision < 0 || state.Revision == math.MaxInt64 {
		return ErrControlState
	}
	r, err := s.relation(ctx, tx, controlTable)
	if err != nil {
		return err
	}
	actual, err := s.target(ctx, tx, r.oid)
	if err != nil {
		return err
	}
	if actual != state.Target {
		return migrate.ErrPlanChanged
	}
	query := `UPDATE ` + s.qualified(controlTable) + ` SET revision = revision + 1 WHERE singleton = true AND epoch = $1::UUID AND revision = $2`
	args := []any{state.Epoch, state.Revision}
	if payload != "" {
		query = `UPDATE ` + s.qualified(controlTable) + ` SET revision = revision + 1, payload = $3::JSONB WHERE singleton = true AND epoch = $1::UUID AND revision = $2 AND pg_catalog.octet_length(($3::JSONB)::STRING) <= 8388608`
		args = append(args, payload)
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return storageError(ctx, err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return storageError(ctx, err)
	}
	if changed != 1 {
		return migrate.ErrPlanChanged
	}
	return nil
}

func decodeStoragePayload(raw string) (journalPayload, error) {
	var payload journalPayload
	if len(raw) == 0 || len(raw) > maxJournalBytes {
		return payload, ErrControlState
	}
	probe := json.NewDecoder(strings.NewReader(raw))
	probe.UseNumber()
	first, err := probe.Token()
	if err != nil || first != json.Delim('{') {
		return payload, ErrControlState
	}
	count := 0
	applied := false
	if !storageJSON(probe, first, 0, &count, &applied) || !applied {
		return payload, ErrControlState
	}
	if _, err := probe.Token(); err != io.EOF {
		return payload, ErrControlState
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return journalPayload{}, ErrControlState
	}
	return payload, nil
}

// Inspect the bounded closed JSON tree before allocating the typed Applied
// slice. This rejects duplicate case-folded keys, deep nesting and >10k-entry
// arrays even when a corrupt 8MiB document contains millions of tiny objects.
func storageJSON(d *json.Decoder, token json.Token, depth int, count *int, applied *bool) bool {
	(*count)++
	if depth > 16 || *count > 200000 {
		return false
	}
	delim, container := token.(json.Delim)
	if !container {
		return true
	}
	switch delim {
	case '{':
		keys := make(map[string]bool)
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return false
			}
			name, ok := key.(string)
			if !ok {
				return false
			}
			if name != strings.ToLower(name) {
				return false
			}
			if depth == 0 && name == "applied" {
				*applied = true
			}
			if keys[name] {
				return false
			}
			keys[name] = true
			value, err := d.Token()
			if err != nil || !storageJSON(d, value, depth+1, count, applied) {
				return false
			}
		}
		end, err := d.Token()
		return err == nil && end == json.Delim('}')
	case '[':
		length := 0
		for d.More() {
			length++
			if length > plannerMaxApplied {
				return false
			}
			value, err := d.Token()
			if err != nil || !storageJSON(d, value, depth+1, count, applied) {
				return false
			}
		}
		end, err := d.Token()
		return err == nil && end == json.Delim(']')
	default:
		return false
	}
}
