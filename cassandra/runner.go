// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// Runner executes one approved table migration at a time. A caller supplies
// a cluster-aware session and remains responsible for its lifetime.
type Runner struct {
	control   *Journal
	catalog   *Catalog
	catalogID string
}

// NewRunner binds the immutable catalog to a keyspace. Online migrations
// create one new table per version and can supply a matching DROP for Down.
// Bootstrap is an explicit operator step. Construction does not dial or write.
func NewRunner(session *gocql.Session, keyspace string, catalog *Catalog) (*Runner, error) {
	id, err := executionCatalog(catalog)
	if err != nil {
		return nil, err
	}
	control, err := NewJournal(session, keyspace)
	if err != nil {
		return nil, err
	}
	return &Runner{control: control, catalog: catalog, catalogID: id}, nil
}

func catalogScopeError(version string) error {
	return fmt.Errorf("version %s must create a distinct application table and may provide its matching drop: %w", version, migrate.ErrInvalidArgument)
}

type prepared struct {
	plan              Plan
	state             journalState
	target            targetSnapshot
	selection         selection
	newID             string
	beforeFingerprint string
}

// Plan reads the frozen membership, journal and current table from Cassandra.
// The approval covers both catalog directions and the current control revision.
func (r *Runner) Plan(ctx context.Context, dir migrate.Direction) (Plan, error) {
	p, err := r.prepare(ctx, dir)
	return p.plan, err
}

func (r *Runner) prepare(ctx context.Context, dir migrate.Direction) (prepared, error) {
	if r == nil || r.control == nil || r.catalog == nil || ctx == nil || dir != migrate.Up && dir != migrate.Down {
		return prepared{}, migrate.ErrInvalidArgument
	}
	t, state, err := r.control.snapshot(ctx)
	if err != nil {
		return prepared{}, errors.Join(migrate.ErrApprovalTarget, err)
	}
	choice, err := selectMigration(r.catalog, state, dir)
	if err != nil {
		return prepared{}, err
	}
	var evidence tableEvidence
	if choice.file.Version != "" {
		evidence, err = inspectTable(ctx, r.control.session, t, choice.selected.Name)
		if err != nil {
			return prepared{}, err
		}
	}
	return r.review(dir, t, state, choice, evidence)
}

func (r *Runner) review(dir migrate.Direction, t targetSnapshot, state journalState, choice selection, evidence tableEvidence) (prepared, error) {
	p := prepared{plan: Plan{Direction: dir}, target: t, state: state, selection: choice, beforeFingerprint: evidence.Fingerprint}
	m := choice.file
	if m.Version != "" {
		if err := checkStartingTable(choice, evidence); err != nil {
			return prepared{}, err
		}
		p.plan.Version, p.plan.Description, p.plan.Checksum = m.Version, m.Description, m.Checksum
		p.plan.Source = m.UpFile
		if dir == migrate.Down {
			p.plan.Source = m.DownFile
		} else {
			p.newID = tableIDForPlan(t.Identity, r.catalogID, state, m.Version)
		}
		command, err := qualifiedDDL(r.control.keyspace, choice.selected, p.newID)
		if err != nil {
			return prepared{}, err
		}
		p.plan.CQL = command
	}
	p.plan.ID = approvedPlan(p.plan, state, t.Identity, r.catalogID, evidence.ID, evidence.Fingerprint)
	return p, nil
}

func checkStartingTable(s selection, e tableEvidence) error {
	if s.selected.Kind == CreateTable {
		if e.ID != "" {
			return fmt.Errorf("table already exists: %w", migrate.ErrPlanChanged)
		}
		return nil
	}
	if s.beforeID == "" || e.ID != s.beforeID || !e.matches(s.create) {
		return fmt.Errorf("table identity or definition differs from the applied migration: %w", migrate.ErrPlanChanged)
	}
	return nil
}

// Execute refreshes the plan, reserves the next revision with a lightweight
// transaction, and sends the approved DDL once. After a lost reply an operator
// can inspect the claim and reconcile it from the recorded physical evidence.
func (r *Runner) Execute(ctx context.Context, dir migrate.Direction, expectedPlanID string) (Plan, error) {
	if r == nil || r.control == nil || ctx == nil || dir != migrate.Up && dir != migrate.Down {
		return Plan{}, migrate.ErrInvalidArgument
	}
	if !journalHash.MatchString(expectedPlanID) {
		return Plan{}, migrate.ErrPlanChanged
	}
	p, err := r.prepare(ctx, dir)
	if err != nil {
		if errors.Is(err, migrate.ErrNotEnoughApplied) || errors.Is(err, migrate.ErrIrreversible) {
			return Plan{}, errors.Join(migrate.ErrPlanChanged, err)
		}
		return Plan{}, err
	}
	if p.plan.ID != expectedPlanID {
		return Plan{}, migrate.ErrPlanChanged
	}
	if p.plan.Version == "" {
		return p.plan, nil
	}

	var token [16]byte
	if _, err = rand.Read(token[:]); err != nil {
		return Plan{}, err
	}
	claim := journalClaim{Token: hex.EncodeToString(token[:]), Version: p.plan.Version, Checksum: p.plan.Checksum, Direction: dir.String(),
		Target: p.target.Identity, BeforeID: p.selection.beforeID, ExpectedID: p.newID, Statement: p.selection.selected}
	reserved, err := r.control.store.claim(ctx, p.state, claim)
	if err != nil {
		return Plan{}, err
	}
	// Recheck the physical target after winning the claim. Any uncertainty
	// leaves the recorded claim available to operators and bars further plans.
	current, err := readTarget(ctx, r.control.session, r.control.keyspace)
	if err != nil {
		return Plan{}, unresolved(err)
	}
	if current.Identity != claim.Target {
		return Plan{}, unresolved(migrate.ErrPlanChanged)
	}
	e, err := inspectTable(ctx, r.control.session, current, claim.Statement.Name)
	if err != nil {
		return Plan{}, unresolved(err)
	}
	if err = checkStartingTable(p.selection, e); err != nil {
		return Plan{}, unresolved(err)
	}
	if e.Fingerprint != p.beforeFingerprint {
		return Plan{}, unresolved(migrate.ErrPlanChanged)
	}
	q := r.control.session.Query(p.plan.CQL).SetHostID(current.Nodes[0].ID).Idempotent(false).RetryPolicy(nil)
	if err = q.ExecContext(ctx); err != nil {
		// A native transport or coordinator error cannot establish whether the
		// schema change was applied. Preserve the claim; never reissue DDL.
		return Plan{}, unresolved(errors.Join(migrate.ErrCommitOutcomeUnknown, ctx.Err()))
	}
	if err = r.control.await(ctx, reserved); err != nil {
		return Plan{}, err
	}
	return p.plan, nil
}

func (r *Runner) journal() *Journal {
	if r == nil {
		return nil
	}
	return r.control
}

// Initialize provisions the protected control table and its genesis row.
func (r *Runner) Initialize(ctx context.Context) error { return r.journal().Initialize(ctx) }

// InspectClaim reads the pending durable attempt, if present.
func (r *Runner) InspectClaim(ctx context.Context) (*ClaimStatus, error) {
	return r.journal().InspectClaim(ctx)
}

// Resume finalizes a proven outcome without sending application DDL.
func (r *Runner) Resume(ctx context.Context) error { return r.journal().Resume(ctx) }

// Status reports the verified catalog and durable journal. A migration with an
// outstanding dispatch is marked failed until its physical outcome is proven.
func (r *Runner) Status(ctx context.Context) (migrate.Status, error) {
	if r == nil || r.catalog == nil {
		return migrate.Status{}, migrate.ErrInvalidArgument
	}
	_, state, err := r.journal().snapshot(ctx)
	if err != nil {
		return migrate.Status{}, err
	}
	if err := verifyCatalogHistory(r.catalog, state); err != nil {
		return migrate.Status{}, err
	}
	status := migrate.Status{Dirty: state.Claim != nil, Migrations: make([]migrate.Info, 0, len(r.catalog.migrations))}
	if n := len(state.Applied); n > 0 {
		status.Current = state.Applied[n-1].Version
	}
	for i, m := range r.catalog.migrations {
		info := migrate.Info{Migration: migrate.Migration{Version: m.Version, Description: m.Description, Source: m.UpFile, Checksum: m.Checksum, Reversible: m.Reversible, NoTx: true}, State: migrate.StatePending}
		switch {
		case state.Claim != nil && state.Claim.Version == m.Version:
			info.State = migrate.StateFailed
		case i < len(state.Applied):
			info.State = migrate.StateApplied
		default:
			status.Pending++
		}
		status.Migrations = append(status.Migrations, info)
	}
	return status, nil
}
