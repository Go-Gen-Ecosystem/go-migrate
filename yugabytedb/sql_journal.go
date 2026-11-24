// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package yugabytedb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

const journalTable = "gomigrate_control"
const journalPK = "gomigrate_control_pkey"

var journalDefinition = Statement{
	Table: journalTable, PrimaryKey: "slot", isCreate: true,
	Columns: []Column{
		{Name: "slot", Type: "BOOLEAN", NotNull: true},
		{Name: "target", Type: "TEXT", NotNull: true},
		{Name: "epoch", Type: "TEXT", NotNull: true},
		{Name: "control_oid", Type: "BIGINT", NotNull: true},
		{Name: "revision", Type: "BIGINT", NotNull: true},
		{Name: "payload", Type: "BYTEA", NotNull: true},
	},
}

func (s *ysqlSession) controlName() string {
	return `"` + s.schema + `"."` + journalTable + `"`
}

func (s *ysqlSession) control(ctx context.Context) (targetEvidence, tableEvidence, error) {
	target, err := s.target(ctx)
	if err != nil {
		return targetEvidence{}, tableEvidence{}, err
	}
	obj, err := inspectTable(ctx, s.conn, target, journalTable)
	if err == nil && obj.Exists && !obj.matches(journalDefinition, journalPK) {
		err = ErrControlState
	}
	return target, obj, err
}

func (s *ysqlSession) initialize(ctx context.Context) (storedState, error) {
	target, obj, err := s.control(ctx)
	if err != nil {
		return storedState{}, err
	}
	if obj.Exists {
		// An empty pre-existing coordinator could belong to a previous
		// interrupted bootstrap. Only its already durable state is trusted.
		return s.load(ctx)
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return storedState{}, err
	}
	initial, err := encodeJournal(journalPayload{Format: 1, Applied: []appliedRecord{}})
	if err != nil {
		return storedState{}, err
	}
	// All names and types come from the same closed physical definition used
	// to attest the coordinator before every read and mutation.
	create := journalDefinition.definition().RenderWithConstraint(`"`+s.schema+`".`, typeSQL, journalPK)
	if _, err = s.conn.ExecContext(ctx, create); err != nil {
		return storedState{}, errors.Join(migrate.ErrCommitOutcomeUnknown, ysqlDBError(ctx, err))
	}
	after, obj, err := s.control(ctx)
	if err != nil {
		return storedState{}, err
	}
	if !obj.Exists || after.Identity != target.Identity {
		return storedState{}, ErrControlState
	}
	_, err = s.conn.ExecContext(ctx, "INSERT INTO "+s.controlName()+
		" (slot,target,epoch,control_oid,revision,payload) VALUES (true,$1,$2,$3,0,$4)",
		target.Identity, hex.EncodeToString(nonce[:]), int64(obj.OID), initial)
	if err != nil {
		return storedState{}, errors.Join(migrate.ErrCommitOutcomeUnknown, ysqlDBError(ctx, err))
	}
	return s.load(ctx)
}

func (s *ysqlSession) load(ctx context.Context) (storedState, error) {
	target, obj, err := s.control(ctx)
	if err != nil {
		return storedState{}, err
	}
	if !obj.Exists {
		return storedState{}, ErrControlState
	}
	query := `SELECT slot,CASE WHEN pg_catalog.octet_length(target)=64 THEN target ELSE '' END,
CASE WHEN pg_catalog.octet_length(epoch)=32 THEN epoch ELSE '' END,control_oid,revision,
CASE WHEN pg_catalog.octet_length(payload) <= $1 THEN payload END FROM ` + s.controlName() + " LIMIT 2"
	rows, err := s.conn.QueryContext(ctx, query, maxJournalBytes)
	if err != nil {
		return storedState{}, ysqlDBError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	var stored storedState
	var slot bool
	var raw []byte
	if !rows.Next() {
		return storedState{}, errors.Join(ErrControlState, ysqlDBError(ctx, rows.Err()))
	}
	if err = rows.Scan(&slot, &stored.Target, &stored.Epoch, &stored.ControlOID, &stored.Revision, &raw); err != nil {
		return storedState{}, errors.Join(ErrControlState, ysqlDBError(ctx, err))
	}
	if !slot || stored.Target != target.Identity || stored.ControlOID != obj.OID || rows.Next() {
		return storedState{}, ErrControlState
	}
	if err = rows.Err(); err != nil {
		return storedState{}, ysqlDBError(ctx, err)
	}
	stored.Payload, err = decodeJournal(raw)
	if err != nil {
		return storedState{}, err
	}
	return stored, validateJournalScope(stored, s.schema)
}

func (s *ysqlSession) save(ctx context.Context, before storedState, next journalPayload) (storedState, error) {
	target, obj, err := s.control(ctx)
	if err != nil {
		return storedState{}, err
	}
	if !obj.Exists || obj.OID != before.ControlOID || target.Identity != before.Target {
		return storedState{}, migrate.ErrPlanChanged
	}
	if before.Revision == math.MaxInt64 {
		return storedState{}, ErrControlState
	}
	after := before
	after.Revision++
	after.Payload = next
	if err = validateJournalScope(after, s.schema); err != nil {
		return storedState{}, err
	}
	raw, err := encodeJournal(next)
	if err != nil {
		return storedState{}, err
	}
	var revision int64
	err = s.conn.QueryRowContext(ctx, "UPDATE "+s.controlName()+
		" SET revision=revision+1,payload=$1 WHERE slot AND target=$2 AND epoch=$3 AND control_oid=$4 AND revision=$5 RETURNING revision",
		raw, before.Target, before.Epoch, int64(before.ControlOID), before.Revision).Scan(&revision)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return storedState{}, migrate.ErrPlanChanged
	case err != nil:
		return storedState{}, errors.Join(migrate.ErrCommitOutcomeUnknown, ysqlDBError(ctx, err))
	case revision != after.Revision:
		return storedState{}, ErrControlState
	default:
		return after, nil
	}
}
