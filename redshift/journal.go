// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package redshift

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

const controlName = "gomigrate_rs_control"
const historyName = "gomigrate_rs_events"
const maxEvents = 10000

func (r *Runner) control() string { return qualified(r.expected.Schema, controlName) }
func (r *Runner) history() string { return qualified(r.expected.Schema, historyName) }

var controlColumns = []physicalColumn{
	{"singleton", 21, -1, true}, {"instance", 1043, 68, true}, {"namespace", 1043, 68, true}, {"database_name", 1043, 132, true}, {"schema_name", 1043, 132, true}, {"generation", 1043, 68, true},
	{"binding_revision", 20, -1, true}, {"journal_revision", 20, -1, true}, {"journal_head", 1043, 68, true}, {"control_id", 20, -1, true}, {"control_created", 1043, 68, true}, {"history_id", 20, -1, true}, {"history_created", 1043, 68, true}, {"previous_generation", 1043, 68, true}, {"previous_revision", 20, -1, true},
}
var historyColumns = []physicalColumn{{"seq", 20, -1, true}, {"payload", 1043, 8196, true}, {"hash", 1043, 68, true}}

func controlDDL(schema string) string {
	return `CREATE TABLE ` + qualified(schema, controlName) + ` (
singleton SMALLINT NOT NULL ENCODE RAW,instance VARCHAR(64) NOT NULL ENCODE RAW,namespace VARCHAR(64) NOT NULL ENCODE RAW,
database_name VARCHAR(128) NOT NULL ENCODE RAW,schema_name VARCHAR(128) NOT NULL ENCODE RAW,generation VARCHAR(64) NOT NULL ENCODE RAW,
binding_revision BIGINT NOT NULL ENCODE RAW,journal_revision BIGINT NOT NULL ENCODE RAW,journal_head VARCHAR(64) NOT NULL ENCODE RAW,
control_id BIGINT NOT NULL ENCODE RAW,control_created VARCHAR(64) NOT NULL ENCODE RAW,history_id BIGINT NOT NULL ENCODE RAW,history_created VARCHAR(64) NOT NULL ENCODE RAW,
previous_generation VARCHAR(64) NOT NULL ENCODE RAW,previous_revision BIGINT NOT NULL ENCODE RAW) DISTSTYLE EVEN`
}
func historyDDL(schema string) string {
	return `CREATE TABLE ` + qualified(schema, historyName) + ` (seq BIGINT NOT NULL ENCODE RAW,payload VARCHAR(8192) NOT NULL ENCODE RAW,hash VARCHAR(64) NOT NULL ENCODE RAW) DISTSTYLE EVEN`
}

type journalState struct {
	Binding            Binding
	Revision           int64
	Head               string
	Applied, Events    []Receipt
	previousGeneration string
	previousRevision   int64
}

func genesis(instance string) string { return fieldhash.Sum("redshift/genesis/v1", instance) }

func columnsEqual(a, b []physicalColumn) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (r *Runner) controls(ctx context.Context, q queryer) (objectState, objectState, error) {
	c, e := readObject(ctx, q, r.expected.Schema, controlName, r.expected.Database)
	if e != nil {
		return c, objectState{}, errors.Join(ErrControlState, e)
	}
	h, e := readObject(ctx, q, r.expected.Schema, historyName, r.expected.Database)
	if e != nil {
		return c, h, errors.Join(ErrControlState, e)
	}
	if !c.exists || !h.exists || !columnsEqual(c.columns, controlColumns) || !columnsEqual(h.columns, historyColumns) {
		return c, h, ErrControlState
	}
	return c, h, nil
}

// Initialize is the only operation that creates controls. It never adopts a
// partial pair or an existing unmarked table, and never runs application DDL.
func (r *Runner) Initialize(ctx context.Context) error {
	if !r.valid(ctx) {
		return migrate.ErrInvalidArgument
	}
	conn, e := r.db.Conn(ctx)
	if e != nil {
		return databaseError(ctx, e)
	}
	defer func() { _ = conn.Close() }()
	if e = verifyServer(ctx, conn, r.expected); e != nil {
		return e
	}
	const exists = `SELECT COUNT(*) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname IN ('gomigrate_rs_control','gomigrate_rs_events')`
	var count int
	if e = conn.QueryRowContext(ctx, exists, r.expected.Schema).Scan(&count); e != nil {
		return databaseError(ctx, e)
	}
	if count == 2 {
		if e = conn.Close(); e != nil {
			return databaseError(ctx, e)
		}
		_, e = r.InspectBinding(ctx)
		return e
	}
	if count != 0 {
		return ErrControlState
	}
	return transaction(ctx, conn, true, func(tx *sql.Tx) error {
		// No IF NOT EXISTS: concurrent creation aborts this entire attempt.
		for _, ddl := range []string{controlDDL(r.expected.Schema), historyDDL(r.expected.Schema)} {
			if _, e := tx.ExecContext(ctx, ddl); e != nil {
				return databaseError(ctx, e)
			}
		}
		if e := verifyIdentity(ctx, tx, r.expected); e != nil {
			return e
		}
		var random [32]byte
		if _, e := rand.Read(random[:]); e != nil {
			return ErrDatabase
		}
		instance := hex.EncodeToString(random[:])
		for _, name := range []string{controlName, historyName} {
			if _, e := tx.ExecContext(ctx, markerSQL(r.expected.Schema, name, instance)); e != nil {
				return databaseError(ctx, e)
			}
		}
		c, h, e := r.controls(ctx, tx)
		if e != nil {
			return e
		}
		q := `INSERT INTO ` + r.control() + ` VALUES (1,$1,$2,$3,$4,$5,1,0,$6,$7,$8,$9,$10,'',0)`
		result, e := tx.ExecContext(ctx, q, instance, r.expected.Namespace, r.expected.Database, r.expected.Schema, r.expected.RestoreGeneration, genesis(instance), c.id, c.created, h.id, h.created)
		if e != nil {
			return databaseError(ctx, e)
		}
		if e = oneRow(result); e != nil {
			return e
		}
		_, e = r.load(ctx, tx, true)
		return e
	})
}

func (r *Runner) load(ctx context.Context, tx *sql.Tx, enforceGeneration bool) (journalState, error) {
	var st journalState
	if e := verifyIdentity(ctx, tx, r.expected); e != nil {
		return st, e
	}
	c, h, e := r.controls(ctx, tx)
	if e != nil {
		return st, e
	}
	q := `SELECT singleton,instance,namespace,database_name,schema_name,generation,binding_revision,journal_revision,journal_head,control_id,control_created,history_id,history_created,previous_generation,previous_revision FROM ` + r.control() + ` LIMIT 2`
	rows, e := tx.QueryContext(ctx, q)
	if e != nil {
		return st, databaseError(ctx, e)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if e = rows.Err(); e != nil {
			return st, databaseError(ctx, e)
		}
		return st, ErrControlState
	}
	var singleton, cid, hid int64
	var cc, hc string
	if e = rows.Scan(&singleton, &st.Binding.Instance, &st.Binding.Target.Namespace, &st.Binding.Target.Database, &st.Binding.Target.Schema, &st.Binding.Target.RestoreGeneration, &st.Binding.Revision, &st.Revision, &st.Head, &cid, &cc, &hid, &hc, &st.previousGeneration, &st.previousRevision); e != nil {
		return st, databaseError(ctx, e)
	}
	if rows.Next() {
		return st, ErrControlState
	}
	if e = rows.Err(); e != nil {
		return st, databaseError(ctx, e)
	}
	if e = rows.Close(); e != nil {
		return st, databaseError(ctx, e)
	}
	if singleton != 1 || !validDigest(st.Binding.Instance) || st.Binding.Target.Validate() != nil || st.Binding.Revision < 1 || st.Revision < 0 || st.Revision > maxEvents || !validDigest(st.Head) || cid != c.id || cc != c.created || hid != h.id || hc != h.created || tableMarker(c.marker) != st.Binding.Instance || tableMarker(h.marker) != st.Binding.Instance {
		return st, ErrControlState
	}
	if st.Binding.Revision == 1 {
		if st.previousGeneration != "" || st.previousRevision != 0 {
			return st, ErrControlState
		}
	} else if !validDigest(st.previousGeneration) || st.previousGeneration == st.Binding.Target.RestoreGeneration || st.previousRevision != st.Binding.Revision-1 {
		return st, ErrControlState
	}
	actual := st.Binding.Target
	actual.RestoreGeneration = r.expected.RestoreGeneration
	if actual != r.expected || enforceGeneration && st.Binding.Target != r.expected {
		return st, ErrApprovalTarget
	}
	events, e := tx.QueryContext(ctx, `SELECT seq,payload,hash FROM `+r.history()+` ORDER BY seq LIMIT 10001`)
	if e != nil {
		return st, databaseError(ctx, e)
	}
	defer func() { _ = events.Close() }()
	head := genesis(st.Binding.Instance)
	seen := make(map[string]bool)
	versions := make(map[string]bool)
	tables := make(map[string]bool)
	for events.Next() {
		var seq int64
		var raw, hash string
		if e = events.Scan(&seq, &raw, &hash); e != nil {
			return st, databaseError(ctx, e)
		}
		if seq != int64(len(st.Events))+1 || seq > maxEvents || len(raw) > 8192 || hash != fieldhash.Sum(head, raw) {
			return st, ErrControlState
		}
		var row Receipt
		dec := json.NewDecoder(bytes.NewBufferString(raw))
		dec.DisallowUnknownFields()
		if dec.Decode(&row) != nil || dec.Decode(new(any)) != io.EOF {
			return st, ErrControlState
		}
		if row.Revision != seq || !validReceipt(row) || row.Instance != st.Binding.Instance || row.Binding.Instance != st.Binding.Instance || row.Binding.Revision > st.Binding.Revision || row.Binding.Target.Namespace != r.expected.Namespace || row.Binding.Target.Database != r.expected.Database || row.Binding.Target.Schema != r.expected.Schema || seen[row.PlanID] {
			return st, ErrControlState
		}
		seen[row.PlanID] = true
		if row.Direction == migrate.Up {
			if versions[row.Version] || tables[row.Table] {
				return st, ErrControlState
			}
			versions[row.Version], tables[row.Table] = true, true
			st.Applied = append(st.Applied, row)
		} else {
			n := len(st.Applied)
			if n == 0 || !sameCreation(st.Applied[n-1], row) {
				return st, ErrControlState
			}
			delete(versions, row.Version)
			delete(tables, row.Table)
			st.Applied = st.Applied[:n-1]
		}
		st.Events = append(st.Events, row)
		head = hash
	}
	if e = events.Err(); e != nil {
		return st, databaseError(ctx, e)
	}
	if int64(len(st.Events)) != st.Revision || head != st.Head {
		return st, ErrControlState
	}
	return st, nil
}

func validReceipt(r Receipt) bool {
	if r.Revision <= 0 || r.Binding.Target.Validate() != nil || r.Binding.Revision < 1 || !validDigest(r.Instance) || r.Binding.Instance != r.Instance {
		return false
	}
	if r.Target != r.Binding.fingerprint() || !validDigest(r.PlanID) || !validDigest(r.Checksum) || !validDigest(r.Marker) || !validDigest(r.Incarnation) || !validDigest(r.Shape) {
		return false
	}
	if !identifier.MatchString(r.Table) || protected(r.Table) || len(r.Version) > 128 || !numericVersion.MatchString(r.Version) || source.Canonical(r.Version) != r.Version {
		return false
	}
	return r.Direction == migrate.Up || r.Direction == migrate.Down
}
func sameCreation(a, b Receipt) bool {
	return a.Version == b.Version && a.Table == b.Table && a.Checksum == b.Checksum && a.Marker == b.Marker && a.Incarnation == b.Incarnation && a.Shape == b.Shape
}

func (r *Runner) append(ctx context.Context, tx *sql.Tx, st journalState, row Receipt) error {
	if st.Revision == math.MaxInt64 || st.Revision >= maxEvents {
		return ErrControlState
	}
	raw, e := json.Marshal(row)
	if e != nil || len(raw) > 8192 {
		return ErrControlState
	}
	head := fieldhash.Sum(st.Head, string(raw))
	result, e := tx.ExecContext(ctx, `INSERT INTO `+r.history()+` (seq,payload,hash) VALUES ($1,$2,$3)`, row.Revision, string(raw), head)
	if e != nil {
		return databaseError(ctx, e)
	}
	if e = oneRow(result); e != nil {
		return e
	}
	result, e = tx.ExecContext(ctx, `UPDATE `+r.control()+` SET journal_revision=$1,journal_head=$2 WHERE singleton=1 AND instance=$3 AND generation=$4 AND binding_revision=$5 AND journal_revision=$6 AND journal_head=$7`, row.Revision, head, st.Binding.Instance, st.Binding.Target.RestoreGeneration, st.Binding.Revision, st.Revision, st.Head)
	if e != nil {
		return databaseError(ctx, e)
	}
	return oneRow(result)
}

func marker(st journalState, e catalogEntry) string {
	return fieldhash.Sum("redshift/marker/v1", st.Binding.fingerprint(), strconv.FormatInt(st.Revision, 10), e.metadata.Version, e.metadata.Checksum, e.up.Table)
}
