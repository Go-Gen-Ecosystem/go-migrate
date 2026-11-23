// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"context"
	"errors"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
)

type pendingError struct{ cause error }

func (e *pendingError) Error() string {
	const message = "Cassandra migration claim requires inspection"
	if e.cause == nil {
		return message
	}
	if errors.Is(e.cause, migrate.ErrCommitOutcomeUnknown) {
		return "unknown Cassandra write outcome: inspect the recorded claim before recovery"
	}
	return message + ": " + e.cause.Error()
}
func (e *pendingError) Unwrap() error        { return e.cause }
func (e *pendingError) Is(target error) bool { return target == migrate.ErrDirty }
func unresolved(cause error) error           { return &pendingError{cause: cause} }

// Journal supports explicit provisioning and recovery using only the target.
type Journal struct {
	session  *gocql.Session
	keyspace string
	store    *journal
}

// NewJournal opens the control API without a local catalog.
func NewJournal(session *gocql.Session, keyspace string) (*Journal, error) {
	store, err := newJournal(session, keyspace)
	if err != nil {
		return nil, err
	}
	return &Journal{session: session, keyspace: keyspace, store: store}, nil
}
func (j *Journal) valid(ctx context.Context) error {
	if j == nil || j.session == nil || j.store == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return ctx.Err()
}

// Initialize creates the journal on a verified application keyspace.
func (j *Journal) Initialize(ctx context.Context) error {
	if err := j.valid(ctx); err != nil {
		return err
	}
	t, err := readTarget(ctx, j.session, j.keyspace)
	if err != nil {
		return err
	}
	return j.store.initialize(ctx, t.ControlScope)
}

func (j *Journal) snapshot(ctx context.Context) (targetSnapshot, journalState, error) {
	if err := j.valid(ctx); err != nil {
		return targetSnapshot{}, journalState{}, err
	}
	t, err := readTarget(ctx, j.session, j.keyspace)
	if err != nil {
		return targetSnapshot{}, journalState{}, err
	}
	state, err := j.store.read(ctx, t.ControlScope)
	return t, state, err
}

// ClaimStatus identifies a durable attempt and the expected physical table IDs.
// BeforeID is populated for DROP. ExpectedID is populated for CREATE.
type ClaimStatus struct{ Token, Version, Direction, Table, BeforeID, ExpectedID string }

// InspectClaim returns nil for an initialized target with no open claim.
func (j *Journal) InspectClaim(ctx context.Context) (*ClaimStatus, error) {
	_, state, err := j.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	c := state.Claim
	if c == nil {
		return nil, nil
	}
	return &ClaimStatus{Token: c.Token, Version: c.Version, Direction: c.Direction, Table: c.Statement.Name, BeforeID: c.BeforeID, ExpectedID: c.ExpectedID}, nil
}

// Resume checks each member of the recorded target once. An incomplete proof
// leaves the claim pending. It never replays a schema change.
func (j *Journal) Resume(ctx context.Context) error {
	t, state, err := j.snapshot(ctx)
	if err != nil {
		return err
	}
	if state.Claim == nil {
		return nil
	}
	return j.complete(ctx, t, state)
}

func (j *Journal) complete(ctx context.Context, t targetSnapshot, state journalState) error {
	c := state.Claim
	if c == nil || c.Target != t.Identity {
		return unresolved(migrate.ErrPlanChanged)
	}
	e, err := inspectTable(ctx, j.session, t, c.Statement.Name)
	if err != nil {
		return unresolved(err)
	}
	if !observed(c, e) {
		return unresolved(nil)
	}
	_, err = j.store.finish(ctx, state, c.Token)
	if err != nil {
		return unresolved(err)
	}
	return nil
}

func observed(c *journalClaim, e tableEvidence) bool {
	switch c.Statement.Kind {
	case CreateTable:
		return c.ExpectedID != "" && e.ID == c.ExpectedID && e.matches(c.Statement)
	case DropTable:
		return c.BeforeID != "" && e.ID == ""
	default:
		return false
	}
}

func (j *Journal) await(ctx context.Context, state journalState) error {
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		t, err := readTarget(wait, j.session, j.keyspace)
		if err == nil {
			err = j.complete(wait, t, state)
			if err == nil {
				return nil
			}
			// A revision conflict or uncertain journal write is resolved by a
			// fresh control read. Retrying an expired compare-and-set is futile.
			if !errors.Is(err, migrate.ErrDirty) || errors.Is(err, migrate.ErrPlanChanged) || errors.Is(err, migrate.ErrCommitOutcomeUnknown) ||
				errors.Is(err, ErrControlState) {
				return err
			}
		}
		select {
		case <-wait.Done():
			return unresolved(errors.Join(wait.Err(), err))
		case <-ticker.C:
		}
	}
}
