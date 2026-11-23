// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// Runner coordinates one approved distributed DDL statement per migration step.
// The supplied pool belongs to the caller. All pool endpoints must connect to
// the same database and Keeper-backed self-managed cluster.
type Runner struct {
	journal *Journal
	files   []migrationFile
}

func (r *Runner) control() *Journal {
	if r == nil {
		return nil
	}
	return r.journal
}

// NewRunner loads versioned SQL without modifying the database. keeperPath is
// the canonical /gomigrate/<cluster>/<database>/history within KeeperMap.
func NewRunner(db *sql.DB, database, cluster, keeperPath string, migrations fs.FS) (*Runner, error) {
	j, err := NewJournal(db, database, cluster, keeperPath)
	if err != nil {
		return nil, err
	}
	files, err := loadCatalog(migrations, database, cluster)
	if err != nil {
		return nil, err
	}
	return &Runner{journal: j, files: files}, nil
}

// Initialize provisions the shared migration journal. Planning never bootstraps it.
func (r *Runner) Initialize(ctx context.Context) error {
	return r.control().Initialize(ctx)
}

// Plan binds an exact, fully qualified SQL statement to the durable history,
// configured targets and direction. Empty Version means no work in that direction.
type Plan struct {
	ID                     string
	Direction              migrate.Direction
	Version, Checksum, SQL string
	Description, Source    string
}

type prepared struct {
	plan       Plan
	state      journalState
	topology   Topology
	targetHash string
}

// Plan reads a fresh approval for the next version in the selected direction.
func (r *Runner) Plan(ctx context.Context, direction migrate.Direction) (Plan, error) {
	p, err := r.prepare(ctx, direction)
	return p.plan, err
}

// Execute verifies the supplied approval and durably claims a revision before
// sending SQL. A response loss or timeout leaves a recoverable claim. It never
// retries the DDL submission.
func (r *Runner) Execute(ctx context.Context, direction migrate.Direction, planID string) (Plan, error) {
	if len(planID) != sha256.Size*2 {
		return Plan{}, migrate.ErrPlanChanged
	}
	p, err := r.prepare(ctx, direction)
	if err != nil {
		return Plan{}, err
	}
	if p.plan.ID != planID {
		return Plan{}, migrate.ErrPlanChanged
	}
	if p.plan.Version == "" {
		return p.plan, nil
	}
	canonical, err := canonicalSQLHash(ctx, r.journal.db, p.topology, p.plan.SQL)
	if err != nil {
		return Plan{}, err
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return Plan{}, err
	}
	rec := journalRecord{
		Kind: "claim", Token: hex.EncodeToString(token[:]), Direction: direction.String(),
		Version: p.plan.Version, Checksum: p.plan.Checksum, SQLHash: canonical, TopologyHash: p.targetHash,
	}
	if err := r.journal.append(ctx, p.state.Identity, p.state.Revision+1, rec); err != nil {
		if errors.Is(err, ErrJournalWriteUnknown) {
			return Plan{}, dirty(err)
		}
		return Plan{}, err
	}
	if err := submitDDL(ctx, r.journal.db, p.topology, rec.Token, p.plan.SQL); err != nil {
		return Plan{}, dirty(err)
	}
	if err := r.journal.awaitCompletion(ctx, p.topology, rec, p.state.Identity, p.state.Revision+2); err != nil {
		return Plan{}, err
	}
	return p.plan, nil
}

// ClaimStatus describes the outstanding step and its per-host completion
// evidence. InspectClaim returns nil when the journal has no open claim.
type ClaimStatus struct {
	Version   string    `json:"version"`
	Direction string    `json:"direction"`
	Token     string    `json:"token"`
	DDL       DDLReport `json:"ddl"`
}

// InspectClaim reads the journal and correlates its outstanding submission
// with the exact queue entry. It can be called from a fresh process.
func (r *Runner) InspectClaim(ctx context.Context) (*ClaimStatus, error) {
	return r.control().InspectClaim(ctx)
}

// InspectClaim inspects unresolved work using its persisted submission identity.
// No migration source is needed to read queue evidence.
func (j *Journal) InspectClaim(ctx context.Context) (*ClaimStatus, error) {
	check, _, err := j.inspectClaim(ctx)
	return check, err
}

func (j *Journal) inspectClaim(ctx context.Context) (*ClaimStatus, journalState, error) {
	topology, err := j.snapshot(ctx)
	if err != nil {
		return nil, journalState{}, err
	}
	state, err := j.read(ctx)
	if err != nil {
		return nil, journalState{}, err
	}
	claim, ok := outstanding(state)
	if !ok {
		return nil, state, nil
	}
	check := &ClaimStatus{Version: claim.Version, Direction: claim.Direction, Token: claim.Token}
	if topologyFingerprint(topology) != state.membershipHash || state.targetHash != claim.TopologyHash {
		check.DDL = DDLReport{Cluster: j.cluster, State: Unknown, Reason: "topology_changed"}
		return check, state, dirty(migrate.ErrPlanChanged)
	}
	check.DDL, err = inspectSubmission(ctx, j.db, topology, claim.Token, claim.SQLHash)
	if err != nil {
		return check, state, dirty(err)
	}
	return check, state, nil
}

// Resume records completion of an outstanding claim only when its exact
// retained queue entry finished successfully on all of its original targets.
// It does not dispatch SQL or clear failed, expired or unobserved work.
func (r *Runner) Resume(ctx context.Context) error {
	return r.control().Resume(ctx)
}

// Resume records a proven completion from the shared journal without loading
// SQL files. Failed, missing or ambiguous queue evidence retains the claim.
func (j *Journal) Resume(ctx context.Context) error {
	check, state, err := j.inspectClaim(ctx)
	if err != nil || check == nil {
		return err
	}
	claim, _ := outstanding(state)
	return j.finish(ctx, check.DDL, claim, state.Identity, state.Revision+1)
}

func outstanding(s journalState) (journalRecord, bool) {
	if n := len(s.Records); n > 0 && s.Records[n-1].Kind == "claim" {
		return s.Records[n-1], true
	}
	return journalRecord{}, false
}

func (j *Journal) awaitCompletion(ctx context.Context, t Topology, claim journalRecord, identity string, revision uint64) error {
	// Expiry bounds interactive execution even if the caller supplied no
	// deadline. A late DDL worker remains discoverable by Resume.
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		report, err := inspectSubmission(ctx, j.db, t, claim.Token, claim.SQLHash)
		if err != nil {
			return dirty(err)
		}
		if report.State != Pending && report.Reason != "submission_not_observed" {
			return j.finish(ctx, report, claim, identity, revision)
		}
		select {
		case <-ctx.Done():
			return dirty(ctx.Err())
		case <-tick.C:
		}
	}
}

func (j *Journal) finish(ctx context.Context, report DDLReport, claim journalRecord, identity string, revision uint64) error {
	if report.State != Complete {
		return dirty(fmt.Errorf("distributed DDL %s (%s)", report.State, report.Reason))
	}
	claim.Kind = "complete"
	if err := j.append(ctx, identity, revision, claim); err != nil {
		return dirty(err)
	}
	return nil
}

func dirty(cause error) error {
	return &claimError{cause: cause}
}

type claimError struct{ cause error }

func (e *claimError) Error() string {
	return "ClickHouse migration claim remains unresolved: " + e.cause.Error()
}
func (e *claimError) Unwrap() []error { return []error{migrate.ErrDirty, e.cause} }

func (j *Journal) snapshot(ctx context.Context) (Topology, error) {
	if ctx == nil || j == nil || j.db == nil {
		return Topology{}, migrate.ErrInvalidArgument
	}
	ctx = dispatchValues{ctx}
	conn, err := j.db.Conn(ctx)
	if err != nil {
		return Topology{}, readError(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	return j.snapshotOn(ctx, conn)
}

func (j *Journal) snapshotOn(ctx context.Context, conn *sql.Conn) (Topology, error) {
	var current string
	if err := conn.QueryRowContext(ctx, "SELECT currentDatabase() SETTINGS use_query_cache = 0").Scan(&current); err != nil {
		return Topology{}, readError(ctx, err)
	}
	if current != j.database {
		return Topology{}, migrate.ErrApprovalTarget
	}
	t, err := readTopology(ctx, conn, j.cluster)
	t.db = j.db
	return t, err
}

func (r *Runner) prepare(ctx context.Context, direction migrate.Direction) (prepared, error) {
	if direction != migrate.Up && direction != migrate.Down {
		return prepared{}, migrate.ErrInvalidArgument
	}
	t, err := r.control().snapshot(ctx)
	if err != nil {
		return prepared{}, err
	}
	s, err := r.journal.read(ctx)
	if err != nil {
		return prepared{}, errors.Join(migrate.ErrApprovalTarget, err)
	}
	if topologyFingerprint(t) != s.membershipHash {
		return prepared{}, migrate.ErrPlanChanged
	}
	targetHash := s.targetHash
	plan, err := planNext(r.files, s, direction, r.journal.database, targetHash)
	return prepared{plan, s, t, targetHash}, err
}

func topologyFingerprint(t Topology) string {
	// Every field in Target has a total JSON representation. Membership is
	// already sorted, independently of which ingress server observed it.
	members, _ := json.Marshal(t.targets)
	return digest("go-migrate/clickhouse/topology/v1", t.cluster, string(members))
}

func digest(fields ...string) string {
	h := fieldSum(fields...)
	return hex.EncodeToString(h[:])
}

func fieldSum(fields ...string) [sha256.Size]byte {
	// A NUL cannot occur in compiled SQL, target identifiers, JSON or digests.
	return sha256.Sum256([]byte(strings.Join(fields, "\x00")))
}

func appliedCount(files []migrationFile, s journalState) (int, error) {
	// The stack only needs references into the immutable snapshot.
	var applied []*journalRecord
	for i := range s.Records {
		rec := &s.Records[i]
		if rec.Kind != "complete" {
			continue
		}
		switch rec.Direction {
		case "up":
			if len(applied) > 0 && source.Compare(applied[len(applied)-1].Version, rec.Version) >= 0 {
				return 0, ErrJournalState
			}
			applied = append(applied, rec)
		case "down":
			n := len(applied)
			if n == 0 || applied[n-1].Version != rec.Version || applied[n-1].Checksum != rec.Checksum {
				return 0, ErrJournalState
			}
			applied = applied[:n-1]
		default:
			return 0, ErrJournalState
		}
	}
	for i, row := range applied {
		switch {
		case i == len(files) || source.Compare(files[i].version, row.Version) > 0:
			return 0, migrate.ErrMissingMigration
		case files[i].version != row.Version:
			return 0, migrate.ErrOutOfOrder
		case files[i].checksum != row.Checksum:
			return 0, migrate.ErrChecksumMismatch
		}
	}
	return len(applied), nil
}

// Status reports versions, checksums and durable history without dispatching
// DDL. An outstanding claim marks the corresponding migration as dirty even
// before queue evidence is available.
func (r *Runner) Status(ctx context.Context) (migrate.Status, error) {
	if _, err := r.control().snapshot(ctx); err != nil {
		return migrate.Status{}, err
	}
	state, err := r.journal.read(ctx)
	if err != nil {
		return migrate.Status{}, err
	}
	applied, err := appliedCount(r.files, state)
	if err != nil {
		return migrate.Status{}, err
	}
	claim, open := outstanding(state)
	status := migrate.Status{Dirty: open, Migrations: make([]migrate.Info, 0, len(r.files))}
	if applied > 0 {
		status.Current = r.files[applied-1].version
	}
	for i, f := range r.files {
		info := migrate.Info{Migration: migrate.Migration{Version: f.version, Checksum: f.checksum, Description: f.description,
			Source: f.source, NoTx: true, Reversible: f.down != ""}, State: migrate.StatePending}
		switch {
		case open && f.version == claim.Version:
			info.State = migrate.StateFailed
		case i < applied:
			info.State = migrate.StateApplied
		default:
			status.Pending++
		}
		status.Migrations = append(status.Migrations, info)
	}
	return status, nil
}

func planNext(files []migrationFile, s journalState, dir migrate.Direction, database, targetHash string) (Plan, error) {
	if claim, ok := outstanding(s); ok {
		return Plan{}, dirty(fmt.Errorf("version %s has an outstanding %s", claim.Version, claim.Direction))
	}
	i, err := appliedCount(files, s)
	if err != nil {
		return Plan{}, err
	}
	p := Plan{Direction: dir}
	switch {
	case dir == migrate.Up && i < len(files):
		f := files[i]
		p.Version, p.Checksum, p.SQL = f.version, f.checksum, f.up
		p.Description, p.Source = f.description, f.source
	case dir == migrate.Down && i > 0:
		f := files[i-1]
		if f.down == "" {
			return Plan{}, migrate.ErrIrreversible
		}
		p.Version, p.Checksum, p.SQL = f.version, f.checksum, f.down
		p.Description, p.Source = f.description, f.source
	}
	// Without an explicit UUID the ingress server adds a random one when
	// enqueuing CREATE, so retained SQL could not be matched to the approval.
	if strings.HasPrefix(p.SQL, "CREATE TABLE ") {
		id := fieldSum("go-migrate/clickhouse/table/v1", s.Identity, database, strconv.FormatUint(s.Revision, 10), p.Version, p.SQL)
		id[6], id[8] = id[6]&0x0f|0x80, id[8]&0x3f|0x80
		uuid := fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:16])
		p.SQL = strings.Replace(p.SQL, " ON CLUSTER ", " UUID '"+uuid+"' ON CLUSTER ", 1)
	}
	p.ID = digest("go-migrate/clickhouse/plan/v1", s.Identity, database, targetHash, strconv.FormatUint(s.Revision, 10), dir.String(), p.Version, p.Checksum, p.SQL)
	return p, nil
}
