// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package redshift

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/redshifttarget"
)

var (
	// ErrConfig identifies invalid expected target selectors.
	ErrConfig = redshifttarget.ErrConfig
	// ErrDatabase identifies a redacted database operation failure.
	ErrDatabase = errors.New("database operation failed on Redshift")
	// ErrControlState identifies malformed or inconsistent private controls.
	ErrControlState = errors.New("invalid Redshift migration journal")
	// ErrEvidence identifies physical ownership or definition drift.
	ErrEvidence = errors.New("redshift table ownership or definition differs from the recorded evidence")
	// ErrWrongServer identifies a service that is not Amazon Redshift.
	ErrWrongServer = errors.New("the selected server is not Amazon Redshift")
	// ErrApprovalTarget preserves the shared target-refusal identity.
	ErrApprovalTarget = migrate.ErrApprovalTarget
)

// Target is trusted operator configuration. RestoreGeneration is external to
// snapshots; rotate it while write admission is closed and old writes drained.
// An out-of-band same-namespace restore cannot be detected from SQL alone.
type Target = redshifttarget.Target

var redshiftVersion = regexp.MustCompile(`(?:^|\s)Redshift [0-9]+\.[0-9]+`)

// Binding identifies the current SQL fence. Revision changes only on rebind.
type Binding struct {
	Target   Target `json:"target"`
	Instance string `json:"instance"`
	Revision int64  `json:"revision"`
}

func validDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (b Binding) fingerprint() string {
	return fieldhash.Sum("go-migrate/redshift/target/v1", b.Target.Namespace, b.Target.Database, b.Target.Schema, b.Target.RestoreGeneration, b.Instance, strconv.FormatInt(b.Revision, 10))
}

const serverQuery = `SELECT version()`
const identityQuery = `SELECT current_namespace::VARCHAR(64), current_database()::VARCHAR(128)`
const caseQuery = `SHOW enable_case_sensitive_identifier`
const collationQuery = `SELECT db_collation()`

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func verifyServer(ctx context.Context, q queryer, expected Target) error {
	var version string
	if err := q.QueryRowContext(ctx, serverQuery).Scan(&version); err != nil {
		return databaseError(ctx, err)
	}
	if !redshiftVersion.MatchString(version) {
		return errors.Join(ErrWrongServer, ErrApprovalTarget)
	}
	var caseSetting, collation string
	if err := q.QueryRowContext(ctx, caseQuery).Scan(&caseSetting); err != nil {
		return databaseError(ctx, err)
	}
	if err := q.QueryRowContext(ctx, collationQuery).Scan(&collation); err != nil {
		return databaseError(ctx, err)
	}
	if caseSetting != "off" || collation != "case_sensitive" {
		return ErrApprovalTarget
	}
	return verifyIdentity(ctx, q, expected)
}

func verifyIdentity(ctx context.Context, q queryer, expected Target) error {
	var namespace, database string
	if err := q.QueryRowContext(ctx, identityQuery).Scan(&namespace, &database); err != nil {
		return databaseError(ctx, err)
	}
	if namespace != expected.Namespace || database != expected.Database {
		return ErrApprovalTarget
	}
	return nil
}

// InspectBinding checks the live target and its complete journal.
func (r *Runner) InspectBinding(ctx context.Context) (Binding, error) {
	var out Binding
	err := r.locked(ctx, nil, false, func(tx *sql.Tx) error {
		st, e := r.load(ctx, tx, true)
		if e == nil {
			out = st.Binding
		}
		return e
	})
	return out, err
}

// Rebind rotates only RestoreGeneration using an exact prior binding. An exact
// explicit retry of the immediately preceding rotation returns its receipt.
// It never restores a database or closes/drains application ingress.
func (r *Runner) Rebind(ctx context.Context, expected Binding, newTarget Target) (Binding, error) {
	if r == nil || ctx == nil || expected.Target.Validate() != nil || newTarget.Validate() != nil {
		return Binding{}, ErrConfig
	}
	if !validDigest(expected.Instance) || expected.Revision < 1 || expected.Revision == math.MaxInt64 || expected.Target != r.expected {
		return Binding{}, ErrConfig
	}
	if newTarget.Namespace != expected.Target.Namespace || newTarget.Database != expected.Target.Database || newTarget.Schema != expected.Target.Schema || newTarget.RestoreGeneration == expected.Target.RestoreGeneration {
		return Binding{}, ErrConfig
	}
	var out Binding
	err := r.locked(ctx, nil, true, func(tx *sql.Tx) error {
		st, e := r.load(ctx, tx, false)
		if e != nil {
			return e
		}
		if st.Binding.Target == newTarget && st.Binding.Instance == expected.Instance && st.Binding.Revision == expected.Revision+1 && st.previousGeneration == expected.Target.RestoreGeneration && st.previousRevision == expected.Revision {
			out = st.Binding
			return nil
		}
		if st.Binding != expected {
			return ErrApprovalTarget
		}
		q := `UPDATE ` + r.control() + ` SET generation=$1,binding_revision=$2,previous_generation=$3,previous_revision=$4 WHERE singleton=1 AND instance=$5 AND generation=$6 AND binding_revision=$7`
		result, e := tx.ExecContext(ctx, q, newTarget.RestoreGeneration, expected.Revision+1, expected.Target.RestoreGeneration, expected.Revision, expected.Instance, expected.Target.RestoreGeneration, expected.Revision)
		if e != nil {
			return databaseError(ctx, e)
		}
		if e = oneRow(result); e != nil {
			return e
		}
		out = Binding{Target: newTarget, Instance: expected.Instance, Revision: expected.Revision + 1}
		return nil
	})
	if err != nil {
		return Binding{}, err
	}
	return out, nil
}

func databaseError(ctx context.Context, err error) error {
	if ctx != nil && ctx.Err() != nil {
		return errors.Join(ErrDatabase, ctx.Err())
	}
	for _, e := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, e) {
			return errors.Join(ErrDatabase, e)
		}
	}
	// Never retain the driver's message, detail, query, DSN or wrapped error.
	type sqlState interface{ SQLState() string }
	var s sqlState
	if errors.As(err, &s) {
		code := s.SQLState()
		if len(code) == 5 && strings.IndexFunc(code, func(c rune) bool { return (c < '0' || c > '9') && (c < 'A' || c > 'Z') }) < 0 {
			return fmt.Errorf("%w (SQLSTATE %s)", ErrDatabase, code)
		}
	}
	return ErrDatabase
}
