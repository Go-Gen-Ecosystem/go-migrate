// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// ErrControlState means the protected journal is missing, incompatible or corrupt.
// An existing table with no genesis row is never automatically reinitialized.
var ErrControlState = errors.New("the Cassandra migration control state is unavailable or inconsistent")

var errGenesisMissing = errors.New("the Cassandra journal genesis row is absent")

const (
	journalTableName  = "gomigrate_history"
	journalSlot       = "state"
	journalMaxBytes   = 1 << 20
	journalMaxEntries = 10000
)

var (
	journalToken = regexp.MustCompile(`^[0-9a-f]{32}$`)
	journalHash  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type journalApplied struct{ Version, Checksum string }
type journalTable struct{ Name, ID string }
type journalClaim struct {
	Token, Version, Checksum, Direction, Target, BeforeID, ExpectedID string
	Statement                                                         Statement
}
type journalState struct {
	Format                               int
	Keyspace, ControlID, Identity, Scope string
	Revision                             int64
	Applied                              appliedRows
	Tables                               ownedTables
	Claim                                *journalClaim
	controlScope                         string
}

// The storage seam preserves the exact production consistency/transaction path
// while allowing deterministic default tests without a Cassandra process.
type journalStore interface {
	table(context.Context) (string, bool, error)
	create(context.Context, string) error
	read(context.Context) (journalRow, bool, error)
	cas(context.Context, bool, journalRow, journalRow) (bool, error)
}
type journalRow struct {
	Identity string
	Revision int64
	Payload  string
}
type journal struct {
	keyspace string
	store    journalStore
}

func newJournal(session *gocql.Session, keyspace string) (*journal, error) {
	if session == nil || !validKeyspace(keyspace) {
		return nil, migrate.ErrInvalidArgument
	}
	return &journal{keyspace: keyspace, store: &cqlJournal{session: session, keyspace: keyspace, tableName: quote(keyspace) + "." + quote(journalTableName)}}, nil
}

func (j *journal) valid(ctx context.Context, target string) error {
	if j == nil || j.store == nil || ctx == nil || !journalHash.MatchString(target) {
		return migrate.ErrInvalidArgument
	}
	return ctx.Err()
}

func (j *journal) checkSnapshot(state journalState) error {
	if state.Keyspace != j.keyspace || state.Scope != state.controlScope {
		return migrate.ErrPlanChanged
	}
	return nil
}

func (j *journal) initialize(ctx context.Context, target string) error {
	if err := j.valid(ctx, target); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, exists, err := j.store.table(ctx)
	if err != nil {
		return fmt.Errorf("journal bootstrap schema preflight: %w", controlError(ctx, err))
	}
	if exists {
		_, err := j.read(ctx, target)
		if errors.Is(err, errGenesisMissing) {
			return j.observeBootstrap(ctx, target, err)
		}
		return err
	}
	// Only an acknowledged strict CREATE winner may seed genesis. A table
	// surviving a client death before the insert needs operator inspection.
	controlID, err := gocql.RandomUUID()
	if err != nil {
		return ErrControlState
	}
	if err := j.store.create(ctx, controlID.String()); err != nil {
		return j.observeBootstrap(ctx, target, err)
	}
	if err := j.awaitCreatedTable(ctx, controlID.String()); err != nil {
		return fmt.Errorf("journal bootstrap schema visibility: %w", err)
	}
	id := controlID.String()
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return ErrControlState
	}
	state := journalState{Format: 1, Keyspace: j.keyspace, ControlID: id, Identity: hex.EncodeToString(random[:]), Scope: target, controlScope: target}
	row, err := encodeJournal(state)
	if err != nil {
		return err
	}
	applied, err := j.store.cas(ctx, true, journalRow{}, row)
	if err != nil {
		return unknownJournalWrite(ctx)
	}
	if !applied {
		_, err := j.read(ctx, target)
		return err
	}
	_, err = j.read(ctx, target)
	return err
}

func (j *journal) observeBootstrap(ctx context.Context, target string, original error) error {
	// A concurrent strict CREATE winner can still be seeding its single row.
	// Observe boundedly; never INSERT into its existing or uncertain table.
	observation, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		_, err := j.read(observation, target)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errGenesisMissing) && !errors.Is(err, ErrTopology) {
			return controlError(ctx, original)
		}
		select {
		case <-observation.Done():
			return controlError(ctx, original)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (j *journal) awaitCreatedTable(ctx context.Context, id string) error {
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		actual, exists, err := j.store.table(wait)
		if err == nil && exists {
			if actual != id {
				return migrate.ErrPlanChanged
			}
			return nil
		}
		if errors.Is(err, ErrEvidence) {
			return controlError(ctx, err)
		}
		select {
		case <-wait.Done():
			return controlError(wait, err)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (j *journal) read(ctx context.Context, target string) (journalState, error) {
	if err := j.valid(ctx, target); err != nil {
		return journalState{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	id, exists, err := j.store.table(ctx)
	if err != nil {
		return journalState{}, fmt.Errorf("journal schema evidence: %w", controlError(ctx, err))
	}
	if !exists || !isCanonicalJournalUUID(id) {
		return journalState{}, controlError(ctx, ErrControlState)
	}
	row, exists, err := j.store.read(ctx)
	if err != nil {
		return journalState{}, fmt.Errorf("journal singleton read: %w", controlError(ctx, err))
	}
	if !exists {
		return journalState{}, errors.Join(controlError(ctx, ErrControlState), errGenesisMissing)
	}
	state, err := decodeJournal(row)
	if err != nil {
		return journalState{}, err
	}
	if state.Keyspace != j.keyspace || state.ControlID != id || state.Scope != target {
		return journalState{}, migrate.ErrPlanChanged
	}
	state.controlScope = target
	return state, nil
}

func (j *journal) claim(ctx context.Context, expected journalState, claim journalClaim) (journalState, error) {
	if err := j.valid(ctx, expected.controlScope); err != nil {
		return journalState{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := j.checkSnapshot(expected); err != nil {
		return journalState{}, err
	}
	if expected.Claim != nil {
		return journalState{}, unresolved(nil)
	}
	if expected.Revision > math.MaxInt64-2 {
		return journalState{}, migrate.ErrPlanChanged
	}
	if err := validateJournal(expected); err != nil {
		return journalState{}, err
	}
	old := journalRow{Identity: expected.Identity, Revision: expected.Revision}
	if err := validateClaim(claim, expected); err != nil {
		return journalState{}, err
	}
	next := expected
	next.Revision++
	claim.Statement = cloneJournalStatement(claim.Statement)
	next.Claim = &claim
	row, err := encodeJournal(next)
	if err != nil {
		return journalState{}, err
	}
	// The exact completed successor must fit before any DDL may be dispatched.
	completed, err := completedJournal(next, claim.Token)
	if err != nil {
		return journalState{}, err
	}
	if _, err := encodeJournal(completed); err != nil {
		return journalState{}, err
	}
	if err := j.compare(ctx, expected, old, row); err != nil {
		return journalState{}, err
	}
	return next, nil
}

func (j *journal) finish(ctx context.Context, expected journalState, token string) (journalState, error) {
	if err := j.valid(ctx, expected.controlScope); err != nil {
		return journalState{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := j.checkSnapshot(expected); err != nil {
		return journalState{}, err
	}
	if err := validateJournal(expected); err != nil {
		return journalState{}, err
	}
	old := journalRow{Identity: expected.Identity, Revision: expected.Revision}
	next, err := completedJournal(expected, token)
	if err != nil {
		return journalState{}, err
	}
	row, err := encodeJournal(next)
	if err != nil {
		return journalState{}, err
	}
	if err := j.compare(ctx, expected, old, row); err != nil {
		return journalState{}, err
	}
	return next, nil
}

func (j *journal) compare(ctx context.Context, expected journalState, old, next journalRow) error {
	id, exists, err := j.store.table(ctx)
	if err != nil {
		return controlError(ctx, err)
	}
	if !exists || id != expected.ControlID {
		return migrate.ErrPlanChanged
	}
	applied, err := j.store.cas(ctx, false, old, next)
	if err != nil {
		if j.confirmNext(ctx, expected, next) {
			return nil
		}
		return unknownJournalWrite(ctx)
	}
	if !applied {
		// A finalizer may lose to another operator completing this same claim.
		// A clean snapshot losing its claim CAS must never dispatch again.
		if expected.Claim != nil && j.confirmNext(ctx, expected, next) {
			return nil
		}
		return errors.Join(migrate.ErrPlanChanged, ctx.Err())
	}
	return nil
}

func (j *journal) confirmNext(ctx context.Context, expected journalState, next journalRow) bool {
	if ctx.Err() != nil {
		return false
	}
	// Resolve only the exact canonical successor through one fresh SERIAL
	// observation. Neither a matching revision nor claim absence is sufficient.
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	live, err := j.read(check, expected.Scope)
	if err != nil || live.ControlID != expected.ControlID || live.Identity != expected.Identity || live.Revision != next.Revision {
		return false
	}
	verified, err := encodeJournal(live)
	return err == nil && verified == next
}

func completedJournal(state journalState, token string) (journalState, error) {
	claim := state.Claim
	if claim == nil || claim.Token != token || !journalToken.MatchString(token) || state.Revision == math.MaxInt64 {
		return journalState{}, migrate.ErrPlanChanged
	}
	if err := validateClaim(*claim, state); err != nil {
		return journalState{}, err
	}
	state.Applied = slices.Clone(state.Applied)
	state.Tables = slices.Clone(state.Tables)
	if claim.Direction == "up" {
		state.Applied = append(state.Applied, journalApplied{claim.Version, claim.Checksum})
		state.Tables = append(state.Tables, journalTable{claim.Statement.Name, claim.ExpectedID})
		slices.SortFunc(state.Tables, func(a, b journalTable) int { return strings.Compare(a.Name, b.Name) })
	} else {
		state.Applied = state.Applied[:len(state.Applied)-1]
		for i, table := range state.Tables {
			if table.Name == claim.Statement.Name {
				state.Tables = append(state.Tables[:i], state.Tables[i+1:]...)
				break
			}
		}
	}
	state.Revision++
	state.Claim = nil
	return state, nil
}

func cloneJournalStatement(st Statement) Statement {
	st.Columns = slices.Clone(st.Columns)
	st.PartitionKey = slices.Clone(st.PartitionKey)
	st.ClusteringKey = slices.Clone(st.ClusteringKey)
	return st
}

func isCanonicalJournalUUID(value string) bool {
	id, ok := canonicalUUID(value)
	return ok && id == value
}

func validateClaim(claim journalClaim, state journalState) error {
	if !journalToken.MatchString(claim.Token) || !journalHash.MatchString(claim.Target) || !journalHash.MatchString(claim.Checksum) || len(claim.Version) > 128 || !numericVersion.MatchString(claim.Version) || source.Canonical(claim.Version) != claim.Version {
		return ErrControlState
	}
	compiled, err := compileStatement([]byte(claim.Statement.CQL))
	if err != nil || compiled.Kind != claim.Statement.Kind || compiled.Name != claim.Statement.Name || compiled.CQL != claim.Statement.CQL || !slices.Equal(compiled.Columns, claim.Statement.Columns) || !slices.Equal(compiled.PartitionKey, claim.Statement.PartitionKey) || !slices.Equal(compiled.ClusteringKey, claim.Statement.ClusteringKey) {
		return ErrControlState
	}
	if claim.Direction == "up" && claim.Statement.Kind == CreateTable {
		if claim.BeforeID != "" || !isCanonicalJournalUUID(claim.ExpectedID) || len(state.Applied) > 0 && source.Compare(state.Applied[len(state.Applied)-1].Version, claim.Version) >= 0 {
			return ErrControlState
		}
		hash := sha256.Sum256([]byte(claim.Statement.CQL))
		if hex.EncodeToString(hash[:]) != claim.Checksum {
			return ErrControlState
		}
		for _, table := range state.Tables {
			if table.Name == claim.Statement.Name || table.ID == claim.ExpectedID {
				return ErrControlState
			}
		}
		return nil
	}
	if claim.Direction != "down" || claim.Statement.Kind != DropTable || claim.ExpectedID != "" || !isCanonicalJournalUUID(claim.BeforeID) || len(state.Applied) == 0 {
		return ErrControlState
	}
	last := state.Applied[len(state.Applied)-1]
	if last.Version != claim.Version || last.Checksum != claim.Checksum {
		return ErrControlState
	}
	for _, table := range state.Tables {
		if table.Name == claim.Statement.Name && table.ID == claim.BeforeID {
			return nil
		}
	}
	return ErrControlState
}

func encodeJournal(state journalState) (journalRow, error) {
	if err := validateJournal(state); err != nil {
		return journalRow{}, err
	}
	payload, err := json.Marshal(state)
	if err != nil || len(payload) > journalMaxBytes {
		return journalRow{}, ErrControlState
	}
	return journalRow{state.Identity, state.Revision, string(payload)}, nil
}

func decodeJournal(row journalRow) (journalState, error) {
	if len(row.Payload) > journalMaxBytes {
		return journalState{}, ErrControlState
	}
	var state journalState
	if json.Unmarshal([]byte(row.Payload), &state) != nil || validateJournal(state) != nil {
		return journalState{}, ErrControlState
	}
	canonical, err := json.Marshal(state)
	if err != nil || !bytes.Equal(canonical, []byte(row.Payload)) || row.Identity != state.Identity || row.Revision != state.Revision {
		return journalState{}, ErrControlState
	}
	return state, nil
}

func validateJournal(state journalState) error {
	if state.Format != 1 || !validKeyspace(state.Keyspace) || !isCanonicalJournalUUID(state.ControlID) || !journalToken.MatchString(state.Identity) || !journalHash.MatchString(state.Scope) || state.Revision < 0 || state.Revision/2 < int64(len(state.Applied)) || (state.Revision%2 == 0) != (state.Claim == nil) || len(state.Applied) > journalMaxEntries || len(state.Tables) > journalMaxEntries {
		return ErrControlState
	}
	for i, row := range state.Applied {
		if len(row.Version) > 128 || !numericVersion.MatchString(row.Version) || source.Canonical(row.Version) != row.Version || !journalHash.MatchString(row.Checksum) || i > 0 && source.Compare(state.Applied[i-1].Version, row.Version) >= 0 {
			return ErrControlState
		}
	}
	ids := make(map[string]bool, len(state.Tables))
	for i, table := range state.Tables {
		if len(table.Name) == 0 || len(table.Name) > 48 || protectedName(table.Name) || !isCanonicalJournalUUID(table.ID) || ids[table.ID] || i > 0 && state.Tables[i-1].Name >= table.Name {
			return ErrControlState
		}
		for n := range len(table.Name) {
			if !cqlschema.NameByte(table.Name[n]) {
				return ErrControlState
			}
		}
		ids[table.ID] = true
	}
	if len(state.Applied) != len(state.Tables) {
		return ErrControlState
	}
	if state.Claim != nil {
		return validateClaim(*state.Claim, state)
	}
	return nil
}

func controlError(ctx context.Context, err error) error {
	var cancellation error
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			cancellation = cause
			break
		}
	}
	var metadata error
	if errors.Is(err, ErrTopology) {
		metadata = ErrTopology
	}
	if errors.Is(err, ErrEvidence) {
		metadata = ErrEvidence
	}
	return errors.Join(ErrControlState, migrate.ErrApprovalTarget, ctx.Err(), cancellation, metadata)
}
func unknownJournalWrite(ctx context.Context) error {
	return unresolved(errors.Join(migrate.ErrCommitOutcomeUnknown, ctx.Err()))
}
