// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cratedb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"slices"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

const controlName = "gomigrate_control"
const epochPrefix = "gm_control_"

func controlDefinition() Statement {
	return Statement{
		Table: controlName, PrimaryKey: "slot", isCreate: true,
		Columns: []Column{
			{Name: "slot", Type: "INTEGER", NotNull: true},
			{Name: "target", Type: "TEXT", NotNull: true},
			{Name: "incarnation", Type: "TEXT", NotNull: true},
			{Name: "revision", Type: "BIGINT", NotNull: true},
			{Name: "payload", Type: "TEXT", NotNull: true},
		},
	}
}

// Application SQL cannot address the control table. Only this exact internal
// shape is admitted when the same metadata reader inspects its storage.
func observedDefinitionValid(s Statement) bool {
	if s.Table != controlName {
		return s.valid()
	}
	want := controlDefinition()
	return s.isCreate && s.PrimaryKey == want.PrimaryKey && slices.Equal(s.Columns, want.Columns)
}

type sqlBackend struct {
	db     *sql.DB
	schema string
}

type sqlSession struct {
	conn     *sql.Conn
	schema   string
	relation string
	observer observer
}

func (b sqlBackend) withSession(ctx context.Context, fn func(backendSession) error) error {
	conn, err := b.db.Conn(ctx)
	if err != nil {
		return databaseError(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	initial, err := readObserver(ctx, conn)
	if err != nil {
		return err
	}
	return fn(&sqlSession{conn: conn, schema: b.schema, relation: `"` + b.schema + `"."` + controlName + `"`, observer: initial})
}

func (s *sqlSession) object(ctx context.Context, table string) (TableEvidence, error) {
	if !relationIdentifier(table) {
		return TableEvidence{}, migrate.ErrInvalidArgument
	}
	return s.inspect(ctx, table)
}

func (s *sqlSession) inspect(ctx context.Context, table string) (TableEvidence, error) {
	e, err := inspectTableSession(ctx, s.conn, s.schema, table)
	if err != nil {
		return TableEvidence{}, err
	}
	if string(e.ClusterID) != s.observer.cluster || string(e.NodeID) != s.observer.node {
		return TableEvidence{}, migrate.ErrApprovalTarget
	}
	return e, nil
}

func (s *sqlSession) initialize(ctx context.Context) (storedState, error) {
	e, err := s.inspect(ctx, controlName)
	if err != nil {
		return storedState{}, err
	}
	if e.State == Present {
		return s.read(ctx, e)
	}
	if e.State != Absent {
		return storedState{}, ErrControlState
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return storedState{}, err
	}
	epoch := hex.EncodeToString(nonce[:])
	query := controlDefinition().definition().RenderWithConstraint(`"`+s.schema+`".`, nil, epochPrefix+epoch)
	query += ` CLUSTERED INTO 1 SHARDS WITH ("translog.durability"='REQUEST')`
	// Strict CREATE gives only its acknowledged creator authority to seed
	// the slot. A crash before INSERT leaves an explicitly uninitialized table.
	if err := s.dispatch(ctx, query); err != nil {
		return storedState{}, err
	}
	e, err = s.inspect(ctx, controlName)
	if err != nil {
		return storedState{}, err
	}
	if e.State != Present || e.PrimaryKeyConstraint != epochPrefix+epoch {
		return storedState{}, ErrControlState
	}
	genesis, err := encodeJournal(journalPayload{Format: 1, Applied: journalRows{}})
	if err != nil {
		return storedState{}, err
	}
	target := targetFingerprint(e.ClusterID, e.NodeID, s.schema)
	insert := "INSERT INTO " + s.relation + " (slot,target,incarnation,revision,payload) VALUES (1,$1,$2,0,$3)"
	result, err := s.conn.ExecContext(ctx, insert, target, e.Fingerprint, string(genesis))
	if err := confirmedWrite(ctx, result, err); err != nil {
		return storedState{}, err
	}
	return s.load(ctx)
}

func (s *sqlSession) load(ctx context.Context) (storedState, error) {
	e, err := s.inspect(ctx, controlName)
	if err != nil {
		return storedState{}, err
	}
	return s.read(ctx, e)
}

func (s *sqlSession) read(ctx context.Context, e TableEvidence) (storedState, error) {
	epoch, ok := strings.CutPrefix(e.PrimaryKeyConstraint, epochPrefix)
	if e.State != Present || !ok || !journalHex(epoch, 32) {
		return storedState{}, ErrControlState
	}
	// Equality on the complete primary key is a realtime document get. A scan
	// can lag a committed CAS until the next refresh. Bound every returned
	// string in SQL before the driver materializes corrupted external input.
	query := "SELECT _seq_no,_primary_term,revision,CASE WHEN octet_length(target)=64 THEN target END," +
		"CASE WHEN octet_length(incarnation)=64 THEN incarnation END," +
		"CASE WHEN octet_length(payload)<=$1 THEN payload END FROM " + s.relation + " WHERE slot=1"
	st := storedState{Epoch: epoch, ControlID: e.StorageID}
	var target, incarnation, payload sql.NullString
	err := s.conn.QueryRowContext(ctx, query, int64(maxJournalBytes)).Scan(&st.SeqNo, &st.PrimaryTerm, &st.Revision, &target, &incarnation, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return storedState{}, ErrControlState
	}
	if err != nil {
		return storedState{}, errors.Join(ErrControlState, databaseError(ctx, err))
	}
	if target.String != targetFingerprint(e.ClusterID, e.NodeID, s.schema) || incarnation.String != e.Fingerprint || !payload.Valid {
		return storedState{}, ErrControlState
	}
	st.Target = target.String
	st.Payload, err = decodeJournal([]byte(payload.String))
	if err != nil {
		return storedState{}, err
	}
	if err := validateJournalScope(st, s.schema); err != nil {
		return storedState{}, err
	}
	return st, nil
}

func (s *sqlSession) save(ctx context.Context, before storedState, next journalPayload) (storedState, error) {
	if before.Revision == math.MaxInt64 || before.SeqNo == math.MaxInt64 {
		return storedState{}, ErrControlState
	}
	raw, err := encodeJournal(next)
	if err != nil {
		return storedState{}, err
	}
	want := before
	want.Revision++
	want.Payload = next
	// The actual next sequence can skip values. Test the minimum possible
	// successful sequence so malformed transitions fail before any write.
	want.SeqNo++
	if err := validateJournalScope(want, s.schema); err != nil {
		return storedState{}, err
	}
	current, err := s.load(ctx)
	if err != nil {
		return storedState{}, err
	}
	if current.Target != before.Target || current.Epoch != before.Epoch || current.ControlID != before.ControlID ||
		current.SeqNo != before.SeqNo || current.PrimaryTerm != before.PrimaryTerm || current.Revision != before.Revision {
		return storedState{}, migrate.ErrPlanChanged
	}
	query := "UPDATE " + s.relation + " SET revision=$1,payload=$2 WHERE slot=1 AND _seq_no=$3 AND _primary_term=$4"
	result, err := s.conn.ExecContext(ctx, query, want.Revision, string(raw), before.SeqNo, before.PrimaryTerm)
	if err := confirmedWrite(ctx, result, err); err != nil {
		return storedState{}, err
	}
	after, err := s.load(ctx)
	if err != nil {
		return storedState{}, errors.Join(migrate.ErrCommitOutcomeUnknown, err)
	}
	if after.Target != before.Target || after.Epoch != before.Epoch || after.ControlID != before.ControlID ||
		after.Revision != want.Revision || after.SeqNo <= before.SeqNo || after.PrimaryTerm < before.PrimaryTerm {
		return storedState{}, errors.Join(migrate.ErrCommitOutcomeUnknown, ErrControlState)
	}
	// A successful conditional write and its exact next logical revision bind
	// the document. Compare its bytes too before giving permission to dispatch.
	observed, err := encodeJournal(after.Payload)
	if err != nil || !slices.Equal(raw, observed) {
		return storedState{}, errors.Join(migrate.ErrCommitOutcomeUnknown, ErrControlState)
	}
	return after, nil
}

func confirmedWrite(ctx context.Context, result sql.Result, err error) error {
	if err != nil {
		return errors.Join(migrate.ErrCommitOutcomeUnknown, databaseError(ctx, err))
	}
	if result == nil {
		return migrate.ErrCommitOutcomeUnknown
	}
	n, err := result.RowsAffected()
	switch {
	case err != nil:
		return errors.Join(migrate.ErrCommitOutcomeUnknown, databaseError(ctx, err))
	case n == 1:
		return nil
	case n == 0:
		return migrate.ErrPlanChanged
	default:
		return errors.Join(migrate.ErrCommitOutcomeUnknown, ErrControlState)
	}
}

func (s *sqlSession) dispatch(ctx context.Context, query string) error {
	current, err := readObserver(ctx, s.conn)
	if err != nil {
		return err
	}
	if current != s.observer {
		return migrate.ErrApprovalTarget
	}
	// A pinned sql.Conn never transparently retries Exec on another connection.
	_, err = s.conn.ExecContext(ctx, query)
	if err != nil {
		return errors.Join(migrate.ErrCommitOutcomeUnknown, databaseError(ctx, err))
	}
	return nil
}
