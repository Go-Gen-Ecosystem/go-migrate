// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"strconv"
	"strings"

	goch "github.com/ClickHouse/clickhouse-go/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/clickhousecloudtarget"
)

// CloudTarget is an operator-supplied service, endpoint and restore binding.
type CloudTarget = clickhousecloudtarget.Target

// ValidateCloudTarget validates a binding without connecting to its service.
func ValidateCloudTarget(t CloudTarget) error {
	if err := clickhousecloudtarget.Validate(t); err != nil {
		return errors.Join(migrate.ErrInvalidArgument, err)
	}
	return nil
}

// ErrCloudUnresolved means there is insufficient positive dispatch evidence.
// The durable claim remains pending; the DDL must never be resubmitted.
var ErrCloudUnresolved = errors.New("ClickHouse Cloud dispatch remains unresolved")

// ErrCloudReceiptMissing means this binding has no positive receipt for an ID.
// Absence is inconclusive, including after a lost response.
var ErrCloudReceiptMissing = errors.New("ClickHouse Cloud receipt is inconclusive")

// CloudBinding adds the server-observed Shared database UUID to the operator's
// target. Physical compute node identities are deliberately not service IDs.
type CloudBinding struct {
	Target       CloudTarget `json:"target"`
	DatabaseUUID string      `json:"database_uuid"`
}

// CloudPlan approves one bounded CREATE. DROP is always irreversible in this
// profile because Cloud does not provide an identity-conditional DROP here.
type CloudPlan struct {
	Plan
	Binding      CloudBinding
	JournalEpoch string
	Revision     uint64
	Table        string
	TableUUID    string
	Marker       string
	Shape        string
	Reversible   bool
}

// CloudReceipt is an immutable positive completion scoped to one binding.
type CloudReceipt struct {
	PlanID, Version, Table, TableUUID, Marker, Shape string
	Direction                                        migrate.Direction
	Binding                                          CloudBinding
	JournalEpoch                                     string
	Revision                                         uint64
}

// CloudClaim identifies a dispatched or potentially undispatched pending step.
// CanResume requires positive query-log and physical-object evidence.
type CloudClaim struct {
	PlanID, Token, QueryID, Version, SQL, Table, TableUUID, Marker, Shape, User string
	Direction                                                                   migrate.Direction
	Binding                                                                     CloudBinding
	JournalEpoch                                                                string
	Revision                                                                    uint64
	CanResume                                                                   bool
}

// CloudRunner owns no pool. Its caller must confine every physical connection
// to Target.Endpoint with hostname-verified TLS, no redirects/fallback routes,
// and the intended authenticated principal. ServiceID is operator supplied.
// External control-table mutation must be excluded. This is a CREATE-only
// profile: SQL is limited to 4096 bytes, history to 4096 immutable events and
// 16 MiB, with completion capacity reserved before a claim. It is not hosted
// conformance evidence. Shared and strict KeeperMap capabilities are mandatory.
type CloudRunner struct {
	db      *sql.DB
	target  CloudTarget
	files   []migrationFile
	catalog bool
}

// NewCloudRunner validates the target and restricted catalog without I/O.
// A nil catalog permits Initialize, InspectClaim, Resume and Receipt only.
// The immutable genesis binds the restore generation: changing it requires a
// separately reviewed rotation facility, not a new table/path or auto-reset.
func NewCloudRunner(db *sql.DB, target CloudTarget, fsys fs.FS) (*CloudRunner, error) {
	if db == nil {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ValidateCloudTarget(target); err != nil {
		return nil, err
	}
	r := &CloudRunner{db: db, target: target, catalog: fsys != nil}
	if fsys == nil {
		return r, nil
	}
	files, err := loadCloudExecutableCatalog(fsys, target.Database)
	if err != nil {
		return nil, err
	}
	r.files = files
	return r, nil
}

// ValidateCloudRunnerCatalog validates the executable CREATE-only profile
// without I/O. Unlike the broader syntax-only ValidateCloudCatalog, it requires
// distinct CREATE targets and matching optional DROP
// sections (which remain irreversible). Identifiers TTL, PROJECTION, CONSTRAINT
// and ATTACH are conservatively excluded until definition parsing supports them.
func ValidateCloudRunnerCatalog(fsys fs.FS, database string) error {
	_, err := loadCloudExecutableCatalog(fsys, database)
	return err
}

func loadCloudExecutableCatalog(fsys fs.FS, database string) ([]migrationFile, error) {
	if cloudUnsafe.MatchString(database) {
		return nil, migrate.ErrInvalidArgument
	}
	files, err := loadCloudCatalog(fsys, database)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		m := createTable.FindStringSubmatch(f.up)
		if m == nil || len(f.up) > cloudMaxSQL || len(f.source) > 512 || len(f.description) > 512 {
			return nil, migrate.ErrInvalidArgument
		}
		table := strings.Trim(m[2], "`")
		if seen[table] || strings.HasPrefix(strings.ToLower(table), "gomigrate_") {
			return nil, migrate.ErrInvalidArgument
		}
		seen[table] = true
		if f.down != "" {
			down := dropTable.FindStringSubmatch(f.down)
			if down == nil || strings.Trim(down[2], "`") != table {
				return nil, migrate.ErrInvalidArgument
			}
		}
		if _, err := cloudDefinition(f.up); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// Plan reads one exact approval; it never provisions a journal or dispatches DDL.
func (r *CloudRunner) Plan(ctx context.Context, dir migrate.Direction) (CloudPlan, error) {
	p, _, err := r.cloudPrepare(ctx, dir)
	return p, err
}

func (r *CloudRunner) cloudPrepare(ctx context.Context, dir migrate.Direction) (CloudPlan, cloudState, error) {
	if r == nil || !r.catalog || ctx == nil || (dir != migrate.Up && dir != migrate.Down) {
		return CloudPlan{}, cloudState{}, migrate.ErrInvalidArgument
	}
	if dir == migrate.Down {
		return CloudPlan{}, cloudState{}, migrate.ErrIrreversible
	}
	s, err := r.cloudRead(ctx)
	if err != nil {
		return CloudPlan{}, s, err
	}
	if _, open := s.pending(); open {
		return CloudPlan{}, s, errors.Join(migrate.ErrDirty, ErrCloudUnresolved)
	}
	i, err := r.cloudApplied(s)
	if err != nil {
		return CloudPlan{}, s, err
	}
	for _, row := range s.records {
		if row.Kind == "complete" {
			if err := r.cloudMatch(ctx, row); err != nil {
				return CloudPlan{}, s, err
			}
		}
	}
	p := CloudPlan{Plan: Plan{Direction: dir}, Binding: s.binding(), JournalEpoch: s.epoch(), Revision: s.revision()}
	if i == len(r.files) {
		p.ID = digest("go-migrate/cloud/noop/v1", cloudBindingHash(p.Binding), s.epoch(), s.head().Hash, strconv.FormatUint(p.Revision, 10), dir.String())
		return p, s, nil
	}
	f := r.files[i]
	d, _ := cloudDefinition(f.up)
	p.Version, p.Checksum, p.Description, p.Source = f.version, f.checksum, f.description, f.source
	p.Table, p.Shape = d.table, d.shape()
	seed := digest("go-migrate/cloud/create/v1", s.head().Hash, s.epoch(), cloudBindingHash(p.Binding), strconv.FormatUint(p.Revision, 10), p.Version, p.Checksum, f.up)
	p.TableUUID = cloudSeedUUID(seed)
	p.Marker = "gomigrate_cloud_v1_" + seed
	p.SQL = "CREATE TABLE `" + r.target.Database + "`.`" + p.Table + "` UUID '" + p.TableUUID + "' " + d.tail + " COMMENT '" + p.Marker + "'"
	p.ID = digest("go-migrate/cloud/plan/v1", seed, p.SQL)
	if object, err := r.cloudObserve(ctx, p.Table); err != nil {
		return CloudPlan{}, s, err
	} else if object.exists {
		return CloudPlan{}, s, migrate.ErrPlanChanged
	}
	return p, s, nil
}

// Execute claims the reviewed revision before one dispatch. Any ambiguous DDL
// response leaves the claim pending, even when the table subsequently exists.
func (r *CloudRunner) Execute(ctx context.Context, dir migrate.Direction, approvedID string) (CloudPlan, error) {
	p, s, err := r.cloudPrepare(ctx, dir)
	if err != nil {
		return CloudPlan{}, err
	}
	if !journalHash.MatchString(approvedID) || p.ID != approvedID {
		return CloudPlan{}, migrate.ErrPlanChanged
	}
	if p.Version == "" {
		return p, nil
	}
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return CloudPlan{}, err
	}
	token := hex.EncodeToString(bytes[:])
	user, err := r.cloudUser(ctx)
	if err != nil {
		return CloudPlan{}, err
	}
	record := cloudRecord{Kind: "claim", PlanID: p.ID, Version: p.Version, Checksum: p.Checksum, SQL: p.SQL, Table: p.Table,
		TableUUID: p.TableUUID, Marker: p.Marker, Shape: p.Shape, Token: token, QueryID: "gomigrate-cloud-" + token, User: user}
	if err := r.cloudAppend(ctx, s, record); err != nil {
		return CloudPlan{}, err
	}
	// The append's strict-key conflict is the inter-operator fence. Do not retry
	// this dispatch, including after cancellation or a missing acknowledgement.
	dispatch := goch.Context(dispatchValues{ctx}, goch.WithQueryID(record.QueryID), goch.WithSettings(goch.Settings{
		"database_replicated_allow_explicit_uuid": 1, "log_queries": 1, "log_queries_probability": 1,
		"log_queries_min_query_duration_ms": 0, "log_comment": record.Token, "max_execution_time": 30,
	}))
	if err := r.cloudExec(dispatch, p.SQL); err != nil {
		return CloudPlan{}, errors.Join(migrate.ErrDirty, ErrCloudUnresolved, readError(ctx, err))
	}
	s, err = r.cloudRead(ctx)
	if err != nil {
		return CloudPlan{}, errors.Join(migrate.ErrDirty, ErrCloudUnresolved, err)
	}
	for _, completed := range s.records {
		if completed.Kind == "complete" && completed.Token == token && completed.PlanID == p.ID {
			return p, nil
		}
	}
	claim, ok := s.pending()
	if !ok || claim.Token != token {
		return CloudPlan{}, errors.Join(migrate.ErrDirty, ErrJournalState)
	}
	if err := r.cloudMatch(ctx, claim); err != nil {
		return CloudPlan{}, errors.Join(migrate.ErrDirty, ErrCloudUnresolved, err)
	}
	claim.Kind = "complete"
	if err := r.cloudAppend(ctx, s, claim); err != nil {
		return CloudPlan{}, errors.Join(migrate.ErrDirty, err)
	}
	return p, nil
}

func (r *CloudRunner) cloudApplied(s cloudState) (int, error) {
	n := 0
	for _, row := range s.records[1:] {
		if row.Kind != "complete" {
			continue
		}
		if n >= len(r.files) || r.files[n].version != row.Version {
			return 0, migrate.ErrMissingMigration
		}
		if r.files[n].checksum != row.Checksum {
			return 0, migrate.ErrChecksumMismatch
		}
		n++
	}
	return n, nil
}

// Status requires the catalog and reports every Cloud installation irreversible.
func (r *CloudRunner) Status(ctx context.Context) (migrate.Status, error) {
	if r == nil || !r.catalog {
		return migrate.Status{}, migrate.ErrInvalidArgument
	}
	s, err := r.cloudRead(ctx)
	if err != nil {
		return migrate.Status{}, err
	}
	n, err := r.cloudApplied(s)
	if err != nil {
		return migrate.Status{}, err
	}
	claim, dirty := s.pending()
	status := migrate.Status{Dirty: dirty, Migrations: make([]migrate.Info, 0, len(r.files))}
	for i, f := range r.files {
		info := migrate.Info{Migration: migrate.Migration{Version: f.version, Checksum: f.checksum, Source: f.source, Description: f.description, NoTx: true}, State: migrate.StatePending}
		switch {
		case i < n:
			info.State, status.Current = migrate.StateApplied, f.version
		case dirty && f.version == claim.Version:
			info.State = migrate.StateFailed
		default:
			status.Pending++
		}
		status.Migrations = append(status.Migrations, info)
	}
	return status, nil
}

// Validate checks the bounded catalog, journal and all completed physical UUIDs.
func (r *CloudRunner) Validate(ctx context.Context) error {
	if r == nil || !r.catalog {
		return migrate.ErrInvalidArgument
	}
	s, err := r.cloudRead(ctx)
	if err != nil {
		return err
	}
	if _, err := r.cloudApplied(s); err != nil {
		return err
	}
	for _, row := range s.records {
		if row.Kind == "complete" {
			if err := r.cloudMatch(ctx, row); err != nil {
				return err
			}
		}
	}
	if _, ok := s.pending(); ok {
		return errors.Join(migrate.ErrDirty, ErrCloudUnresolved)
	}
	return nil
}

// InspectClaim needs no source. A missing/disabled log never grants recovery.
func (r *CloudRunner) InspectClaim(ctx context.Context) (*CloudClaim, error) {
	s, err := r.cloudRead(ctx)
	if err != nil {
		return nil, err
	}
	c, ok := s.pending()
	if !ok {
		return nil, nil
	}
	claim := &CloudClaim{PlanID: c.PlanID, Token: c.Token, QueryID: c.QueryID, Version: c.Version, SQL: c.SQL, Table: c.Table,
		TableUUID: c.TableUUID, Marker: c.Marker, Shape: c.Shape, User: c.User, Direction: migrate.Up, Binding: s.binding(), JournalEpoch: s.epoch(), Revision: c.Revision}
	err = r.cloudCompletionEvidence(ctx, c)
	if err == nil {
		claim.CanResume = true
		return claim, nil
	}
	return claim, err
}

// Resume only appends a finish after positive exact managed query-log and
// physical identity evidence. It never submits the CREATE again.
func (r *CloudRunner) Resume(ctx context.Context) error {
	s, err := r.cloudRead(ctx)
	if err != nil {
		return err
	}
	c, open := s.pending()
	if !open {
		return nil
	}
	if err := r.cloudCompletionEvidence(ctx, c); err != nil {
		return errors.Join(migrate.ErrDirty, ErrCloudUnresolved, err)
	}
	c.Kind = "complete"
	return r.cloudAppend(ctx, s, c)
}

// Receipt reads only immutable history within the current exact binding.
func (r *CloudRunner) Receipt(ctx context.Context, id string) (CloudReceipt, error) {
	if !journalHash.MatchString(id) {
		return CloudReceipt{}, migrate.ErrInvalidArgument
	}
	s, err := r.cloudRead(ctx)
	if err != nil {
		return CloudReceipt{}, err
	}
	for _, row := range s.records {
		if row.Kind == "complete" && row.PlanID == id {
			return CloudReceipt{PlanID: id, Version: row.Version, Table: row.Table, TableUUID: row.TableUUID, Marker: row.Marker, Shape: row.Shape,
				Direction: migrate.Up, Binding: s.binding(), JournalEpoch: s.epoch(), Revision: row.Revision}, nil
		}
	}
	return CloudReceipt{}, ErrCloudReceiptMissing
}

func cloudBindingHash(b CloudBinding) string {
	return digest("go-migrate/cloud/binding/v1", b.Target.Endpoint, b.Target.ServiceID, b.Target.Database, b.Target.RestoreGeneration, b.DatabaseUUID)
}

func cloudUUID(id string) bool {
	return serverID.MatchString(id) && id == strings.ToLower(id) && id != "00000000-0000-0000-0000-000000000000"
}

func cloudSeedUUID(seed string) string {
	return seed[:8] + "-" + seed[8:12] + "-8" + seed[13:16] + "-a" + seed[17:20] + "-" + seed[20:32]
}
