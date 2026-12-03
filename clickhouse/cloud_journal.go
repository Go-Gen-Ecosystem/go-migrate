// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

const cloudJournalComment = "gomigrate_cloud_journal_v1"

type cloudRecord struct {
	Kind      string       `json:"kind"`
	Revision  uint64       `json:"revision"`
	Epoch     string       `json:"epoch"`
	Binding   CloudBinding `json:"binding"`
	PlanID    string       `json:"plan_id"`
	Version   string       `json:"version"`
	Checksum  string       `json:"checksum"`
	SQL       string       `json:"sql"`
	Table     string       `json:"table"`
	TableUUID string       `json:"table_uuid"`
	Marker    string       `json:"marker"`
	Shape     string       `json:"shape"`
	Token     string       `json:"token"`
	QueryID   string       `json:"query_id"`
	User      string       `json:"user"`
	Prev      string       `json:"prev"`
	Hash      string       `json:"hash"`
}

func (c cloudRecord) hash() string {
	c.Hash = ""
	encoded, _ := json.Marshal(c)
	return digest("go-migrate/cloud/event/v1", string(encoded))
}

type cloudState struct {
	records []cloudRecord
	bytes   int
}

func (s cloudState) head() cloudRecord     { return s.records[len(s.records)-1] }
func (s cloudState) binding() CloudBinding { return s.records[0].Binding }
func (s cloudState) epoch() string         { return s.records[0].Epoch }
func (s cloudState) revision() uint64      { return s.head().Revision }
func (s cloudState) pending() (cloudRecord, bool) {
	c := s.head()
	return c, c.Kind == "claim"
}

func cloudPath(b CloudBinding) string {
	// The namespace depends only on observed physical database identity. An
	// alias, service label or generation change cannot select another history.
	return "/gomigrate/cloud/" + strings.ReplaceAll(b.DatabaseUUID, "-", "") + "/history"
}

func (r *CloudRunner) cloudTable() string {
	return "`" + r.target.Database + "`.`" + journalTable + "`"
}

// Initialize provisions only the journal after verifying the managed Shared
// target and strict insert/explicit UUID capabilities. Existing empty or
// incompatible control objects are refused; healthy initialization is read-only.
func (r *CloudRunner) Initialize(ctx context.Context) error {
	b, err := r.cloudBinding(ctx)
	if err != nil {
		return err
	}
	present, err := r.cloudJournalSchema(ctx, b)
	if err != nil {
		return err
	}
	if present {
		_, err := r.cloudRead(ctx)
		return err
	}
	create := "CREATE TABLE " + r.cloudTable() + " (revision UInt64, payload String) ENGINE = KeeperMap('" + cloudPath(b) + "') PRIMARY KEY revision COMMENT '" + cloudJournalComment + "'"
	if err := r.cloudExec(dispatchValues{ctx}, create); err != nil {
		return errors.Join(ErrJournalWriteUnknown, readError(ctx, err))
	}
	present, err = r.cloudJournalSchema(ctx, b)
	if err != nil || !present {
		return errors.Join(ErrJournalState, err)
	}
	current, err := r.cloudBinding(ctx)
	if err != nil || current != b {
		return errors.Join(migrate.ErrApprovalTarget, err)
	}
	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return err
	}
	genesis := cloudRecord{Kind: "genesis", Epoch: hex.EncodeToString(entropy[:]), Binding: b}
	genesis.Hash = genesis.hash()
	if err := r.cloudInsert(ctx, genesis); err != nil {
		return err
	}
	_, err = r.cloudRead(ctx)
	return err
}

func (r *CloudRunner) cloudJournalSchema(ctx context.Context, b CloudBinding) (bool, error) {
	rows, err := r.db.QueryContext(dispatchValues{ctx}, `SELECT engine, engine_full, primary_key, comment FROM system.tables WHERE database = ? AND name = ? LIMIT 2`+cloudSettings, r.target.Database, journalTable)
	if err != nil {
		return false, readError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return false, finishRows(ctx, rows)
	}
	var engine, full, primary, comment string
	if err := rows.Scan(&engine, &full, &primary, &comment); err != nil {
		return false, readError(ctx, err)
	}
	j := &Journal{path: cloudPath(b)}
	if rows.Next() || engine != "KeeperMap" || !j.validEngineFull(full) || cloudNormalize(primary) != "revision" || comment != cloudJournalComment {
		return false, ErrJournalState
	}
	if err := finishRows(ctx, rows); err != nil {
		return false, err
	}
	columns, err := r.db.QueryContext(dispatchValues{ctx}, cloudColumns, r.target.Database, journalTable)
	if err != nil {
		return false, readError(ctx, err)
	}
	defer func() { _ = columns.Close() }()
	count := 0
	for columns.Next() {
		var name, typ, kind, expression string
		var position uint64
		if err := columns.Scan(&name, &typ, &kind, &expression, &position); err != nil {
			return false, readError(ctx, err)
		}
		count++
		if count > 2 || position != uint64(count) || kind != "" || expression != "" ||
			(count == 1 && (name != "revision" || typ != "UInt64")) || (count == 2 && (name != "payload" || typ != "String")) {
			return false, ErrJournalState
		}
	}
	if err := finishRows(ctx, columns); err != nil {
		return false, err
	}
	if count != 2 {
		return false, ErrJournalState
	}
	return true, nil
}

func (r *CloudRunner) cloudRead(ctx context.Context) (cloudState, error) {
	b, err := r.cloudBinding(ctx)
	if err != nil {
		return cloudState{}, err
	}
	if present, err := r.cloudJournalSchema(ctx, b); err != nil || !present {
		return cloudState{}, errors.Join(ErrJournalState, err)
	}
	rows, err := r.db.QueryContext(dispatchValues{ctx}, "SELECT revision, payload FROM "+r.cloudTable()+" ORDER BY revision LIMIT 4098"+cloudSettings)
	if err != nil {
		return cloudState{}, readError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	s := cloudState{}
	seen := make(map[string]bool)
	for rows.Next() {
		var revision uint64
		var payload string
		if err := rows.Scan(&revision, &payload); err != nil {
			return cloudState{}, readError(ctx, err)
		}
		s.bytes += len(payload) + journalRowOverhead
		var row cloudRecord
		if len(s.records) > cloudMaxRecords || len(payload) > cloudMaxPayload || s.bytes > cloudMaxBytes || revision != uint64(len(s.records)) ||
			!canonicalJSON(payload, &row) || row.Revision != revision || !journalHash.MatchString(row.Epoch) || row.Hash != row.hash() {
			return cloudState{}, ErrJournalState
		}
		if row.Binding != b {
			return cloudState{}, migrate.ErrApprovalTarget
		}
		if revision == 0 {
			want := cloudRecord{Kind: "genesis", Epoch: row.Epoch, Binding: b}
			want.Hash = want.hash()
			if row != want {
				return cloudState{}, ErrJournalState
			}
		} else {
			if row.Prev != s.head().Hash || row.Epoch != s.epoch() || !validCloudRecord(row) {
				return cloudState{}, ErrJournalState
			}
			if s.head().Kind == "claim" {
				want := s.head()
				want.Kind, want.Revision, want.Prev, want.Hash = "complete", revision, row.Prev, ""
				want.Hash = want.hash()
				if row != want {
					return cloudState{}, ErrJournalState
				}
			} else if row.Kind != "claim" || seen["plan:"+row.PlanID] || seen["token:"+row.Token] || seen["table:"+row.Table] {
				return cloudState{}, ErrJournalState
			}
			seen["plan:"+row.PlanID], seen["token:"+row.Token], seen["table:"+row.Table] = true, true, true
		}
		s.records = append(s.records, row)
	}
	if err := finishRows(ctx, rows); err != nil {
		return cloudState{}, err
	}
	if len(s.records) == 0 {
		return cloudState{}, ErrJournalState
	}
	current, err := r.cloudBinding(ctx)
	if err != nil || current != b {
		return cloudState{}, errors.Join(migrate.ErrApprovalTarget, err)
	}
	return s, nil
}

func validCloudRecord(c cloudRecord) bool {
	valid := (c.Kind == "claim" || c.Kind == "complete") && journalHash.MatchString(c.PlanID) && journalHash.MatchString(c.Checksum) &&
		journalHash.MatchString(c.Shape) && len(c.SQL) <= cloudMaxSQL+256 && c.SQL != "" && clusterName.MatchString(c.Table) &&
		cloudUUID(c.TableUUID) && c.Marker == "gomigrate_cloud_v1_"+strings.TrimPrefix(c.Marker, "gomigrate_cloud_v1_") &&
		journalHash.MatchString(strings.TrimPrefix(c.Marker, "gomigrate_cloud_v1_")) && journalToken.MatchString(c.Token) &&
		c.QueryID == "gomigrate-cloud-"+c.Token && c.User != "" && len(c.User) <= 256 && len(c.Version) <= 128 && journalVersion.MatchString(c.Version) && source.Canonical(c.Version) == c.Version
	if !valid {
		return false
	}
	prefix := "CREATE TABLE `" + c.Binding.Target.Database + "`.`" + c.Table + "` UUID '" + c.TableUUID + "' "
	suffix := " COMMENT '" + c.Marker + "'"
	if !strings.HasPrefix(c.SQL, prefix) || !strings.HasSuffix(c.SQL, suffix) {
		return false
	}
	base := "CREATE TABLE `" + c.Binding.Target.Database + "`.`" + c.Table + "` " + strings.TrimSuffix(strings.TrimPrefix(c.SQL, prefix), suffix)
	d, err := cloudDefinition(base)
	seed := strings.TrimPrefix(c.Marker, "gomigrate_cloud_v1_")
	if err != nil || d.shape() != c.Shape || c.TableUUID != cloudSeedUUID(seed) || c.PlanID != digest("go-migrate/cloud/plan/v1", seed, c.SQL) {
		return false
	}
	if c.Kind == "claim" {
		return seed == digest("go-migrate/cloud/create/v1", c.Prev, c.Epoch, cloudBindingHash(c.Binding), strconv.FormatUint(c.Revision-1, 10), c.Version, c.Checksum, base)
	}
	return true
}

func (r *CloudRunner) cloudAppend(ctx context.Context, expected cloudState, row cloudRecord) error {
	current, err := r.cloudRead(ctx)
	if err != nil {
		return err
	}
	if current.head() != expected.head() {
		if row.Kind == "complete" && cloudHasCompletion(current, row) {
			return nil
		}
		return ErrJournalConflict
	}
	if row.Kind == "claim" {
		if _, open := current.pending(); open {
			return ErrJournalConflict
		}
	} else {
		claim, open := current.pending()
		want := row
		want.Kind = "claim"
		if !open || want != claim {
			return ErrJournalState
		}
	}
	row.Revision, row.Epoch, row.Binding, row.Prev = current.revision()+1, current.epoch(), current.binding(), current.head().Hash
	row.Hash = row.hash()
	encoded, _ := json.Marshal(row)
	needed, rowsNeeded := cloudAppendBytes(row), uint64(1)
	if row.Kind == "claim" {
		rowsNeeded = 2
	}
	if !validCloudRecord(row) || len(encoded) > cloudMaxPayload || !cloudAppendFits(current.bytes, row) || current.revision()+rowsNeeded > cloudMaxRecords || current.bytes+needed > cloudMaxBytes {
		return ErrJournalState
	}
	if err := r.cloudInsert(ctx, row); err != nil {
		return err
	}
	readback, err := r.cloudRead(ctx)
	if err != nil || readback.revision() < row.Revision || readback.records[row.Revision] != row {
		return errors.Join(ErrJournalWriteUnknown, err)
	}
	return nil
}

func cloudAppendBytes(row cloudRecord) int {
	encoded, _ := json.Marshal(row)
	needed := len(encoded) + journalRowOverhead
	if row.Kind == "claim" {
		complete := row
		complete.Kind, complete.Revision, complete.Prev = "complete", row.Revision+1, row.Hash
		complete.Hash = complete.hash()
		finish, _ := json.Marshal(complete)
		needed += len(finish) + journalRowOverhead
	}
	return needed
}

func cloudAppendFits(used int, row cloudRecord) bool {
	encoded, _ := json.Marshal(row)
	if len(encoded) > cloudMaxPayload {
		return false
	}
	if row.Kind == "claim" {
		finish := row
		finish.Kind, finish.Revision, finish.Prev = "complete", row.Revision+1, row.Hash
		finish.Hash = finish.hash()
		payload, _ := json.Marshal(finish)
		if len(payload) > cloudMaxPayload {
			return false
		}
	}
	return used+cloudAppendBytes(row) <= cloudMaxBytes
}

func cloudHasCompletion(s cloudState, claim cloudRecord) bool {
	for _, row := range s.records {
		if row.Kind != "complete" {
			continue
		}
		candidate := row
		candidate.Kind, candidate.Revision, candidate.Prev, candidate.Hash = claim.Kind, claim.Revision, claim.Prev, claim.Hash
		if candidate == claim {
			return true
		}
	}
	return false
}

func (r *CloudRunner) cloudInsert(ctx context.Context, row cloudRecord) error {
	payload, _ := json.Marshal(row)
	query := keeperInsertQuery(r.cloudTable())
	if err := r.cloudExec(dispatchValues{ctx}, query, row.Revision, string(payload)); err != nil {
		// A positive duplicate-key response can be classified by immutable
		// readback. No insert is retried, and no unacknowledged claim dispatches.
		observed, readErr := r.cloudRead(ctx)
		if readErr == nil && observed.revision() >= row.Revision && observed.records[row.Revision] != row {
			return ErrJournalConflict
		}
		return errors.Join(ErrJournalWriteUnknown, readError(ctx, err), readErr)
	}
	return nil
}
