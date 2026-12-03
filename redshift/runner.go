// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package redshift

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
)

// Runner owns no connections beyond an operation. The caller owns the pool;
// every physical connection must reach the same writable Redshift database.
// Independent writers must not copy private controls or ownership comments.
type Runner struct {
	db       *sql.DB
	expected Target
	catalog  *Catalog
}

// NewRunner performs offline validation. A nil catalog permits bootstrap,
// binding inspection/rotation and receipt lookup without migration sources.
func NewRunner(db *sql.DB, expected Target, catalog *Catalog) (*Runner, error) {
	if db == nil || expected.Validate() != nil {
		return nil, ErrConfig
	}
	if catalog != nil {
		seen := make(map[string]bool, len(catalog.entries))
		for _, e := range catalog.entries {
			if e.up.Schema != "" && e.up.Schema != expected.Schema || seen[e.up.Table] {
				return nil, ErrConfig
			}
			seen[e.up.Table] = true
		}
	}
	return &Runner{db: db, expected: expected, catalog: catalog}, nil
}

// Plan describes the exact next operation. Empty Version means Up is current.
// SQL displays both DDL and generated metadata SQL in execution order.
type Plan struct {
	ID, Target, Version, Description, Source, Checksum, Table, SQL, DDL, MetadataSQL, Marker string
	Direction                                                                                migrate.Direction
	Revision                                                                                 int64
	Reversible                                                                               bool
	Binding                                                                                  Binding
}

// Receipt is immutable commit evidence. Its revision is the journal revision
// after the change; Binding.Revision is the independent generation revision.
type Receipt struct {
	Revision    int64             `json:"revision"`
	Version     string            `json:"version"`
	Checksum    string            `json:"checksum"`
	Table       string            `json:"table"`
	Incarnation string            `json:"incarnation"`
	Shape       string            `json:"shape"`
	Marker      string            `json:"marker"`
	PlanID      string            `json:"plan_id"`
	Target      string            `json:"target"`
	Instance    string            `json:"instance"`
	Direction   migrate.Direction `json:"direction"`
	Binding     Binding           `json:"binding"`
}

func (r *Runner) valid(ctx context.Context) bool {
	return r != nil && r.db != nil && ctx != nil
}

func (r *Runner) canPlan(ctx context.Context, dir migrate.Direction) bool {
	return r.valid(ctx) && r.catalog != nil && (dir == migrate.Up || dir == migrate.Down)
}

// locked begins with a single ordered LOCK statement, before any query can
// establish the user-table snapshot. extra contains only compiled table names.
func (r *Runner) locked(ctx context.Context, extra []string, writes bool, op func(*sql.Tx) error) error {
	if !r.valid(ctx) {
		return migrate.ErrInvalidArgument
	}
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return databaseError(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	if err = verifyServer(ctx, conn, r.expected); err != nil {
		return err
	}
	return transaction(ctx, conn, writes, func(tx *sql.Tx) error {
		names := []string{r.control(), r.history()}
		for _, name := range extra {
			if !identifier.MatchString(name) || protected(name) {
				return ErrConfig
			}
			names = append(names, qualified(r.expected.Schema, name))
		}
		if _, err := tx.ExecContext(ctx, "LOCK TABLE "+strings.Join(names, ", ")); err != nil {
			return databaseError(ctx, err)
		}
		return op(tx)
	})
}

func transaction(ctx context.Context, conn *sql.Conn, writes bool, op func(*sql.Tx) error) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return databaseError(ctx, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err = op(tx); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		// A transport can lose the reply without marking the pooled connection
		// bad. Receipt lookup must use a fresh physical connection afterward.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		cause := databaseError(ctx, err)
		if writes {
			return errors.Join(migrate.ErrCommitOutcomeUnknown, cause)
		}
		return cause
	}
	return nil
}

func (r *Runner) next(st journalState, dir migrate.Direction) (*catalogEntry, error) {
	if r.catalog == nil || len(st.Applied) > len(r.catalog.entries) {
		return nil, migrate.ErrMissingMigration
	}
	for i, row := range st.Applied {
		e := r.catalog.entries[i]
		if e.metadata.Version != row.Version {
			return nil, migrate.ErrOutOfOrder
		}
		if e.metadata.Checksum != row.Checksum {
			return nil, migrate.ErrChecksumMismatch
		}
		if e.up.Table != row.Table {
			return nil, ErrControlState
		}
	}
	if dir == migrate.Down {
		if len(st.Applied) == 0 {
			return nil, migrate.ErrNotEnoughApplied
		}
		e := &r.catalog.entries[len(st.Applied)-1]
		if !e.metadata.Reversible {
			return nil, migrate.ErrIrreversible
		}
		return e, nil
	}
	if len(st.Applied) == len(r.catalog.entries) {
		return nil, nil
	}
	return &r.catalog.entries[len(st.Applied)], nil
}

func (r *Runner) prepare(ctx context.Context, tx *sql.Tx, st journalState, dir migrate.Direction) (Plan, *catalogEntry, objectState, error) {
	p := Plan{Direction: dir, Revision: st.Revision, Binding: st.Binding, Target: st.Binding.fingerprint()}
	e, err := r.next(st, dir)
	if err != nil {
		return p, e, objectState{}, err
	}
	if e == nil {
		p.ID = fieldhash.Sum("go-migrate/redshift/no-op/v1", p.Target, st.Binding.Instance, strconv.FormatInt(st.Revision, 10), dir.String())
		return p, nil, objectState{}, nil
	}
	if st.Revision >= maxEvents {
		return p, nil, objectState{}, ErrControlState
	}
	o, err := readObject(ctx, tx, r.expected.Schema, e.up.Table, r.expected.Database)
	if err != nil {
		return p, e, o, err
	}
	s := e.up
	p.Marker = marker(st, *e)
	if dir == migrate.Down {
		row := st.Applied[len(st.Applied)-1]
		if err = row.check(o); err != nil {
			return p, e, o, err
		}
		if err = noPolicies(ctx, tx, r.expected.Schema, e.up.Table); err != nil {
			return p, e, o, err
		}
		s, p.Marker = e.down, row.Marker
	} else if o.exists {
		return p, e, o, errors.Join(migrate.ErrPlanChanged, ErrEvidence)
	}
	p.Version, p.Description, p.Source, p.Checksum = e.metadata.Version, e.metadata.Description, e.metadata.Source, e.metadata.Checksum
	p.Table, p.Reversible = s.Table, e.metadata.Reversible
	p.DDL = s.render(r.expected.Schema)
	p.SQL = p.DDL
	if dir == migrate.Up {
		p.MetadataSQL = markerSQL(r.expected.Schema, s.Table, p.Marker)
		p.SQL += ";\n" + p.MetadataSQL
	}
	p.ID = fieldhash.Sum("go-migrate/redshift/plan/v1", p.Target, st.Binding.Instance, strconv.FormatInt(st.Revision, 10), dir.String(), p.Version, p.Source, p.Checksum, p.SQL, p.Marker, o.incarnation, o.shape)
	return p, e, o, nil
}

func (row Receipt) check(o objectState) error {
	if !o.exists || o.incarnation != row.Incarnation || o.shape != row.Shape || tableMarker(o.marker) != row.Marker {
		return errors.Join(migrate.ErrPlanChanged, ErrEvidence)
	}
	return nil
}

// Plan obtains the control lock before reading history. Down uses a preliminary
// read only to discover the lock set, then rereads everything in a new transaction
// whose first operation locks controls and the named application table together.
func (r *Runner) Plan(ctx context.Context, dir migrate.Direction) (Plan, error) {
	if !r.canPlan(ctx, dir) {
		return Plan{}, migrate.ErrInvalidArgument
	}
	var extra []string
	if dir == migrate.Down {
		err := r.locked(ctx, nil, false, func(tx *sql.Tx) error {
			st, err := r.load(ctx, tx, true)
			if err != nil {
				return err
			}
			e, err := r.next(st, dir)
			if err == nil {
				extra = []string{e.up.Table}
			}
			return err
		})
		if err != nil {
			return Plan{}, err
		}
	}
	var out Plan
	err := r.locked(ctx, extra, false, func(tx *sql.Tx) error {
		st, err := r.load(ctx, tx, true)
		if err != nil {
			return err
		}
		if dir == migrate.Down {
			e, err := r.next(st, dir)
			if err != nil {
				return err
			}
			if e.up.Table != extra[0] {
				return migrate.ErrPlanChanged
			}
		}
		out, _, _, err = r.prepare(ctx, tx, st, dir)
		return err
	})
	if err != nil {
		return Plan{}, err
	}
	return out, nil
}

// Execute rechecks the exact approval under the server lock and commits DDL,
// metadata, revision and receipt atomically. It never retries a transaction.
func (r *Runner) Execute(ctx context.Context, dir migrate.Direction, approvedID string) (Plan, error) {
	if !r.canPlan(ctx, dir) {
		return Plan{}, migrate.ErrInvalidArgument
	}
	if !validDigest(approvedID) {
		return Plan{}, migrate.ErrPlanChanged
	}
	preview, err := r.Plan(ctx, dir)
	if err != nil {
		if errors.Is(err, migrate.ErrNotEnoughApplied) || errors.Is(err, migrate.ErrIrreversible) {
			return Plan{}, errors.Join(migrate.ErrPlanChanged, err)
		}
		return Plan{}, err
	}
	if preview.ID != approvedID {
		return Plan{}, migrate.ErrPlanChanged
	}
	var extra []string
	if dir == migrate.Down {
		extra = []string{preview.Table}
	}
	var out Plan
	err = r.locked(ctx, extra, preview.Version != "", func(tx *sql.Tx) error {
		st, err := r.load(ctx, tx, true)
		if err != nil {
			return err
		}
		p, e, before, err := r.prepare(ctx, tx, st, dir)
		if err != nil {
			return err
		}
		if p.ID != approvedID || dir == migrate.Down && p.Table != preview.Table {
			return migrate.ErrPlanChanged
		}
		if e == nil {
			out = p
			return nil
		}
		for _, query := range []string{p.DDL, p.MetadataSQL} {
			if query != "" {
				if _, err = tx.ExecContext(ctx, query); err != nil {
					return databaseError(ctx, err)
				}
			}
		}
		after, err := readObject(ctx, tx, r.expected.Schema, p.Table, r.expected.Database)
		if err != nil {
			return err
		}
		witness := before
		if dir == migrate.Up {
			if !after.matches(e.up) || tableMarker(after.marker) != p.Marker {
				return ErrEvidence
			}
			witness = after
		} else if after.exists {
			return ErrEvidence
		}
		row := Receipt{Revision: st.Revision + 1, Version: p.Version, Checksum: p.Checksum, Table: p.Table, Incarnation: witness.incarnation, Shape: witness.shape, Marker: p.Marker, PlanID: approvedID, Target: p.Target, Instance: st.Binding.Instance, Direction: dir, Binding: st.Binding}
		if err = r.append(ctx, tx, st, row); err != nil {
			return err
		}
		out = p
		return nil
	})
	if err != nil {
		return Plan{}, err
	}
	return out, nil
}

// Receipt returns positive immutable evidence. Absence is inconclusive while
// another operation may still commit, or after out-of-band restoration.
func (r *Runner) Receipt(ctx context.Context, id string) (Receipt, bool, error) {
	if !r.valid(ctx) || !validDigest(id) {
		return Receipt{}, false, migrate.ErrInvalidArgument
	}
	var out Receipt
	var found bool
	err := r.locked(ctx, nil, false, func(tx *sql.Tx) error {
		st, err := r.load(ctx, tx, true)
		if err != nil {
			return err
		}
		for _, row := range st.Events {
			if row.PlanID == id {
				out, found = row, true
			}
		}
		return nil
	})
	return out, found, err
}

// Status compares source checksums and versions with the journal.
func (r *Runner) Status(ctx context.Context) (migrate.Status, error) {
	if !r.canPlan(ctx, migrate.Up) {
		return migrate.Status{}, migrate.ErrInvalidArgument
	}
	var count int
	err := r.locked(ctx, nil, false, func(tx *sql.Tx) error {
		st, err := r.load(ctx, tx, true)
		if err != nil {
			return err
		}
		if _, err = r.next(st, migrate.Up); err != nil {
			return err
		}
		count = len(st.Applied)
		return nil
	})
	if err != nil {
		return migrate.Status{}, err
	}
	out := migrate.Status{Pending: len(r.catalog.entries) - count, Migrations: make([]migrate.Info, len(r.catalog.entries))}
	if count > 0 {
		out.Current = r.catalog.entries[count-1].metadata.Version
	}
	for i, e := range r.catalog.entries {
		state := migrate.StatePending
		if i < count {
			state = migrate.StateApplied
		}
		out.Migrations[i] = migrate.Info{Migration: e.metadata, State: state}
	}
	return out, nil
}

// Validate checks every applied table under the same ordered lock set. It
// refuses concurrent journal movement between discovering and acquiring locks.
func (r *Runner) Validate(ctx context.Context) error {
	if !r.canPlan(ctx, migrate.Up) {
		return migrate.ErrInvalidArgument
	}
	var revision int64
	var binding Binding
	var tables []string
	err := r.locked(ctx, nil, false, func(tx *sql.Tx) error {
		st, err := r.load(ctx, tx, true)
		if err != nil {
			return err
		}
		if _, err = r.next(st, migrate.Up); err != nil {
			return err
		}
		revision, binding = st.Revision, st.Binding
		for _, row := range st.Applied {
			tables = append(tables, row.Table)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return r.locked(ctx, tables, false, func(tx *sql.Tx) error {
		st, err := r.load(ctx, tx, true)
		if err != nil {
			return err
		}
		if st.Revision != revision || st.Binding != binding {
			return migrate.ErrPlanChanged
		}
		for _, row := range st.Applied {
			o, err := readObject(ctx, tx, r.expected.Schema, row.Table, r.expected.Database)
			if err != nil {
				return err
			}
			if err = row.check(o); err != nil {
				return err
			}
		}
		e, err := r.next(st, migrate.Up)
		if err != nil || e == nil {
			return err
		}
		o, err := readObject(ctx, tx, r.expected.Schema, e.up.Table, r.expected.Database)
		if err == nil && o.exists {
			return ErrEvidence
		}
		return err
	})
}
