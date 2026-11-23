// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package scylladb

import (
	"context"
	"errors"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlrunner"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
)

// ErrControlState means the protected journal is missing, incompatible or corrupt.
// An existing table with no genesis row is never automatically reinitialized.
var ErrControlState = errors.New("the ScyllaDB migration control state is unavailable or inconsistent")

// Plan describes one reviewed native CQL change. An empty Version means there
// is no pending Up. CQL contains the exact qualified command to dispatch.
type Plan cqlrunner.Plan

// ClaimStatus identifies a durable attempt and the expected physical table IDs.
// BeforeID is populated for DROP; ExpectedID is populated for CREATE.
type ClaimStatus cqlrunner.ClaimStatus

// Runner executes approved single-table migrations using a durable LWT claim.
// The caller owns the cluster-aware session and its lifetime.
type Runner struct{ core *cqlrunner.Runner }

// Journal supports explicit provisioning and source-free positive recovery.
type Journal struct{ core *cqlrunner.Journal }

// NewRunner binds the immutable catalog to a certified application keyspace.
// Construction does not dial or write. Initialize is an explicit operator step.
func NewRunner(session *gocql.Session, keyspace string, catalog *Catalog) (*Runner, error) {
	if session == nil || catalog == nil {
		return nil, migrate.ErrInvalidArgument
	}
	core, err := cqlrunner.NewRunner(nativeBackend{session, keyspace}, keyspace, catalog, "scylladb")
	if err != nil {
		return nil, runnerError(err)
	}
	return &Runner{core: core}, nil
}

// NewJournal opens the control API without requiring a local catalog.
func NewJournal(session *gocql.Session, keyspace string) (*Journal, error) {
	if session == nil {
		return nil, migrate.ErrInvalidArgument
	}
	core, err := cqlrunner.NewJournal(nativeBackend{session, keyspace}, keyspace)
	if err != nil {
		return nil, runnerError(err)
	}
	return &Journal{core: core}, nil
}
func (r *Runner) engine() *cqlrunner.Runner {
	if r == nil {
		return nil
	}
	return r.core
}
func (j *Journal) engine() *cqlrunner.Journal {
	if j == nil {
		return nil
	}
	return j.core
}

// Plan reads the physical target, protected journal and selected table.
func (r *Runner) Plan(ctx context.Context, dir migrate.Direction) (Plan, error) {
	p, err := r.engine().Plan(ctx, dir)
	return Plan(p), runnerError(err)
}

// Execute refreshes approval, reserves the journal, and dispatches DDL once.
// An uncertain dispatch leaves the claim for inspection; it is never replayed.
func (r *Runner) Execute(ctx context.Context, dir migrate.Direction, id string) (Plan, error) {
	p, err := r.engine().Execute(ctx, dir, id)
	return Plan(p), runnerError(err)
}

// Initialize provisions the protected control table and its genesis row.
func (r *Runner) Initialize(ctx context.Context) error {
	return runnerError(r.engine().Initialize(ctx))
}

// InspectClaim returns the pending durable attempt, if any.
func (r *Runner) InspectClaim(ctx context.Context) (*ClaimStatus, error) {
	c, err := r.engine().InspectClaim(ctx)
	return (*ClaimStatus)(c), runnerError(err)
}

// Resume finalizes a proven physical outcome without sending application DDL.
func (r *Runner) Resume(ctx context.Context) error { return runnerError(r.engine().Resume(ctx)) }

// Status reports catalog history and marks an outstanding claim as failed.
func (r *Runner) Status(ctx context.Context) (migrate.Status, error) {
	s, err := r.engine().Status(ctx)
	return s, runnerError(err)
}

// Initialize creates the journal on a verified application keyspace.
func (j *Journal) Initialize(ctx context.Context) error {
	return runnerError(j.engine().Initialize(ctx))
}

// InspectClaim returns nil for an initialized target with no pending attempt.
func (j *Journal) InspectClaim(ctx context.Context) (*ClaimStatus, error) {
	c, err := j.engine().InspectClaim(ctx)
	return (*ClaimStatus)(c), runnerError(err)
}

// Resume positively reconciles the recorded attempt without replaying DDL.
func (j *Journal) Resume(ctx context.Context) error { return runnerError(j.engine().Resume(ctx)) }
func runnerError(err error) error {
	return cqlrunner.MapError(err, ErrControlState, ErrTopology, ErrEvidence)
}
func backendError(err error) error { return cqlrunner.MetadataError(err, ErrTopology, ErrEvidence) }

type nativeBackend struct {
	session  *gocql.Session
	keyspace string
}

func (b nativeBackend) Target(ctx context.Context) (cqlrunner.Target, error) {
	t, err := InspectKeyspace(ctx, b.session, b.keyspace)
	return cqlrunner.Target{Identity: t.Identity(), ControlScope: fieldhash.Sum("go-migrate/scylladb/control/v1", t.Identity()), Proof: t}, backendError(err)
}
func (b nativeBackend) Table(ctx context.Context, target cqlrunner.Target, name string) (cqlrunner.Evidence, error) {
	t, ok := target.Proof.(Topology)
	if !ok || t.Identity() != target.Identity || fieldhash.Sum("go-migrate/scylladb/control/v1", t.Identity()) != target.ControlScope {
		return cqlrunner.Evidence{}, migrate.ErrApprovalTarget
	}
	e, err := inspectTable(ctx, b.session, t, name)
	return cqlrunner.Evidence{ID: e.ID, Fingerprint: e.Fingerprint, Matches: e.matches}, backendError(err)
}
func (b nativeBackend) ControlTable(ctx context.Context) (string, bool, error) {
	id, exists, err := inspectJournalTable(ctx, b.session, b.keyspace)
	return id, exists, backendError(err)
}
func (b nativeBackend) Query(cql string, args ...any) (*gocql.Query, error) {
	routes, err := (sessionReader{b.session}).routes()
	if err != nil {
		return nil, backendError(err)
	}
	routes, err = normalizeRoutes(routes)
	if err != nil {
		return nil, backendError(err)
	}
	return b.session.Query(cql, args...).SetHostID(routes[0].ID), nil
}
func (b nativeBackend) Dispatch(ctx context.Context, target cqlrunner.Target, cql string) error {
	t, ok := target.Proof.(Topology)
	if !ok || len(t.members) == 0 {
		return migrate.ErrApprovalTarget
	}
	return b.session.Query(cql).SetHostID(t.members[0].ID).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{NumRetries: 0}).SetSpeculativeExecutionPolicy(gocql.NonSpeculativeExecution{}).ExecContext(ctx)
}
