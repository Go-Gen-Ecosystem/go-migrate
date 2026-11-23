// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
)

type memoryJournal struct {
	mu                        sync.Mutex
	id                        string
	row                       *journalRow
	creates, writes           int
	casErr, tableErr, readErr error
	applyOnError              bool
}

func (s *memoryJournal) table(ctx context.Context) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	return s.id, s.id != "", s.tableErr
}
func (s *memoryJournal) create(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.creates++
	if s.id != "" {
		return errors.New("schema conflict")
	}
	s.id = id
	return nil
}
func (s *memoryJournal) read(ctx context.Context) (journalRow, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return journalRow{}, false, err
	}
	if s.readErr != nil {
		return journalRow{}, false, s.readErr
	}
	if s.row == nil {
		return journalRow{}, false, nil
	}
	return *s.row, true, nil
}
func (s *memoryJournal) cas(ctx context.Context, initial bool, expected, next journalRow) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.writes++
	if s.casErr != nil && !s.applyOnError {
		return false, s.casErr
	}
	match := s.row == nil && initial || !initial && s.row != nil && s.row.Identity == expected.Identity && s.row.Revision == expected.Revision
	if match {
		copied := next
		s.row = &copied
	}
	if s.casErr != nil {
		return false, s.casErr
	}
	return match, nil
}

func journalFixture(t *testing.T) (*journal, *memoryJournal, string) {
	t.Helper()
	store := &memoryJournal{}
	j := &journal{keyspace: "Inventory", store: store}
	scope := strings.Repeat("a", 64)
	if err := j.initialize(t.Context(), scope); err != nil {
		t.Fatal(err)
	}
	return j, store, scope
}

func journalCreateClaim(t *testing.T, version string) journalClaim {
	t.Helper()
	st := catalogStatement(t, "CREATE TABLE events(id uuid PRIMARY KEY,title text)")
	hash := sha256.Sum256([]byte(st.CQL))
	return journalClaim{Token: strings.Repeat("b", 32), Version: version, Checksum: hex.EncodeToString(hash[:]), Direction: "up", Target: strings.Repeat("c", 64), ExpectedID: "24b91a72-f661-4171-90f6-d77d3c680681", Statement: st}
}

func TestJournalSingleLWTLifecycleAndReadAfterLastRollback(t *testing.T) {
	j, store, scope := journalFixture(t)
	before, err := j.read(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.initialize(t.Context(), scope); err != nil || store.creates != 1 || store.writes != 1 {
		t.Fatalf("idempotent bootstrap changed genesis: %v", err)
	}
	claim := journalCreateClaim(t, "0")
	reserved, err := j.claim(t.Context(), before, claim)
	if err != nil || reserved.Revision != 1 || reserved.Claim == nil {
		t.Fatalf("reserve=%+v error=%v", reserved, err)
	}
	claim.Statement.Columns[0].Name = "caller-mutated"
	if reserved.Claim.Statement.Columns[0].Name != "id" {
		t.Fatal("claim retains caller-owned statement slices")
	}
	if _, err := j.claim(t.Context(), before, journalCreateClaim(t, "0")); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("stale CAS claimed same revision: %v", err)
	}
	if _, err := j.claim(t.Context(), reserved, journalCreateClaim(t, "1")); !errors.Is(err, migrate.ErrDirty) {
		t.Fatalf("pending claim overwritten: %v", err)
	}
	if _, err := j.finish(t.Context(), reserved, strings.Repeat("d", 32)); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("wrong token finalized claim")
	}
	completed, err := j.finish(t.Context(), reserved, reserved.Claim.Token)
	if err != nil || completed.Revision != 2 || completed.Claim != nil || len(completed.Applied) != 1 || completed.Tables[0].ID != reserved.Claim.ExpectedID {
		t.Fatalf("complete=%+v error=%v", completed, err)
	}
	read, err := j.read(t.Context(), scope)
	if err != nil || read.Identity != before.Identity || read.Revision != 2 {
		t.Fatalf("durable read=%+v error=%v", read, err)
	}
	down := journalClaim{Token: strings.Repeat("e", 32), Version: "0", Checksum: read.Applied[0].Checksum, Direction: "down", Target: strings.Repeat("f", 64), BeforeID: read.Tables[0].ID, Statement: catalogStatement(t, "DROP TABLE events")}
	rollback, err := j.claim(t.Context(), read, down)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.finish(t.Context(), rollback, down.Token); err != nil {
		t.Fatal(err)
	}
	clean, err := j.read(t.Context(), scope)
	if err != nil || clean.Revision != 4 || len(clean.Applied) != 0 || len(clean.Tables) != 0 || clean.Claim != nil || clean.Identity != before.Identity {
		t.Fatalf("last rollback cannot be read: %+v %v", clean, err)
	}
	if !strings.Contains(store.row.Payload, `"Applied":[]`) || !strings.Contains(store.row.Payload, `"Tables":[]`) {
		t.Fatal("rollback fixture did not exercise empty nonnil arrays")
	}
	if _, err := j.claim(t.Context(), clean, journalCreateClaim(t, "0")); err != nil {
		t.Fatalf("fresh lifecycle after rollback failed: %v", err)
	}
}

func TestJournalAmbiguousLWTRequiresExactPositiveReadWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		name                string
		applied, unreadable bool
	}{
		{"before apply", false, false}, {"applied and proved", true, false}, {"applied but unreadable", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, store, scope := journalFixture(t)
			state, err := j.read(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			store.casErr = errors.New("private-password/coordinator-query")
			store.applyOnError = tc.applied
			if tc.unreadable {
				store.readErr = errors.New("private response")
			}
			writes := store.writes
			_, err = j.claim(t.Context(), state, journalCreateClaim(t, "0"))
			if tc.applied && !tc.unreadable {
				if err != nil || store.writes != writes+1 {
					t.Fatalf("exact successor not reconciled: %v", err)
				}
			} else if !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || strings.Contains(err.Error(), "private") || store.writes != writes+1 {
				t.Fatalf("unproved CAS replayed or leaked outcome: %v", err)
			}
			store.casErr = nil
			store.readErr = nil
			read, err := j.read(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			if (read.Claim != nil) != tc.applied {
				t.Fatal("read fabricated the prior LWT outcome")
			}
		})
	}
}

func TestJournalDoesNotReseedMissingOrReplacementControlState(t *testing.T) {
	j, store, scope := journalFixture(t)
	state, err := j.read(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	store.id = "897ec055-1cc7-4156-ac77-c1175c8b8326"
	if _, err := j.read(t.Context(), scope); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("physical replacement adopted old payload: %v", err)
	}
	if _, err := j.claim(t.Context(), state, journalCreateClaim(t, "0")); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("replaced table accepted old claim")
	}
	store.row = nil
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	writes, creates := store.writes, store.creates
	if err := j.initialize(ctx, scope); err == nil || !errors.Is(err, context.DeadlineExceeded) || store.writes != writes || store.creates != creates {
		t.Fatalf("missing existing genesis automatically seeded: %v", err)
	}
}

func TestJournalClosedCanonicalDecoderAndBoundedElements(t *testing.T) {
	j, store, scope := journalFixture(t)
	state, err := j.read(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := j.claim(t.Context(), state, journalCreateClaim(t, "0"))
	if err != nil {
		t.Fatal(err)
	}
	valid := *store.row
	for _, mutate := range []func(*journalState){
		func(s *journalState) { s.Format = 2 }, func(s *journalState) { s.Revision++ },
		func(s *journalState) { s.Identity = "invalid" }, func(s *journalState) { s.Scope = "invalid" },
		func(s *journalState) { s.Claim.Statement.Columns[0].Type = "text" },
		func(s *journalState) { s.Claim.ExpectedID = strings.ToUpper(s.Claim.ExpectedID) },
		func(s *journalState) { s.Claim.Version = "00" }, func(s *journalState) { s.Claim.Checksum = strings.Repeat("0", 64) },
	} {
		var bad journalState
		if err := json.Unmarshal([]byte(valid.Payload), &bad); err != nil {
			t.Fatal(err)
		}
		mutate(&bad)
		payload, _ := json.Marshal(bad)
		row := valid
		row.Payload = string(payload)
		if _, err := decodeJournal(row); !errors.Is(err, ErrControlState) {
			t.Fatalf("corrupt state accepted: %v", err)
		}
	}
	for _, payload := range []string{strings.Replace(valid.Payload, `"Format":1`, `"Format":1,"Format":1`, 1), strings.Replace(valid.Payload, `"Format":1`, `"Format":1,"foreign":true`, 1), valid.Payload + " ", strings.Repeat("x", journalMaxBytes+1)} {
		row := valid
		row.Payload = payload
		if _, err := decodeJournal(row); !errors.Is(err, ErrControlState) {
			t.Fatal("noncanonical or oversized payload accepted")
		}
	}
	var rows appliedRows
	if err := json.Unmarshal([]byte("["+strings.Repeat("{},", 100)+"{}]"), &rows); !errors.Is(err, ErrControlState) || len(rows) != 0 {
		t.Fatal("tiny corrupt entries allocated retained state")
	}
	finished, err := j.finish(t.Context(), reserved, reserved.Claim.Token)
	if err != nil {
		t.Fatal(err)
	}
	finished.Revision = 0
	payload, _ := json.Marshal(finished)
	if _, err := decodeJournal(journalRow{Identity: finished.Identity, Revision: 0, Payload: string(payload)}); !errors.Is(err, ErrControlState) {
		t.Fatal("nonempty history accepted at genesis revision")
	}
}

func TestJournalCapacityRefusesBeforeAnyLWT(t *testing.T) {
	j, store, scope := journalFixture(t)
	base, err := j.read(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		base.Applied = append(base.Applied, journalApplied{Version: strings.Repeat("1", 120) + strconv.Itoa(10000+i), Checksum: strings.Repeat("a", 64)})
		base.Tables = append(base.Tables, journalTable{Name: fmt.Sprintf("entry%05d", i), ID: fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)})
	}
	// Find the last valid complete snapshot with logarithmically many bounded
	// encodes, rather than repeatedly serializing the growing catalog.
	low, high := 0, len(base.Applied)
	for low < high {
		n := (low + high + 1) / 2
		candidate := base
		candidate.Applied = base.Applied[:n]
		candidate.Tables = base.Tables[:n]
		candidate.Revision = int64(2 * n)
		if _, err := encodeJournal(candidate); err == nil {
			low = n
		} else {
			high = n - 1
		}
	}
	base.Applied = base.Applied[:low]
	base.Tables = base.Tables[:low]
	base.Revision = int64(2 * low)
	encoded, err := encodeJournal(base)
	if err != nil {
		t.Fatal(err)
	}
	store.row = &encoded
	claim := journalCreateClaim(t, strings.Repeat("9", 128))
	writes := store.writes
	if _, err := j.claim(t.Context(), base, claim); !errors.Is(err, ErrControlState) || store.writes != writes {
		t.Fatalf("oversized reservation reached LWT: rows=%d error=%v", low, err)
	}
}

func TestJournalInputAndLogicalScopeAreSeparateFromClaimTopology(t *testing.T) {
	for _, keyspace := range []string{"", "system", "SYSTEM_SCHEMA", "has.dot", "has space", strings.Repeat("x", 49)} {
		if _, err := newJournal(&gocql.Session{}, keyspace); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal("invalid keyspace accepted")
		}
	}
	if _, err := newJournal(nil, "Inventory"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal("nil session accepted")
	}
	j, _, scope := journalFixture(t)
	state, err := j.read(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	claim := journalCreateClaim(t, "0")
	if claim.Target == scope {
		t.Fatal("fixture did not distinguish logical/full topology identities")
	}
	if _, err := j.claim(t.Context(), state, claim); err != nil {
		t.Fatalf("full topology incorrectly required to equal stable scope: %v", err)
	}
	if _, err := j.read(t.Context(), scope); err != nil {
		t.Fatal(err)
	}
	if _, err := j.read(t.Context(), strings.Repeat("d", 64)); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("different logical scope accepted: %v", err)
	}
}

func TestJournalQueryPolicyPinsCoordinatorWithoutWeakeningLWT(t *testing.T) {
	const host = "24b91a72-f661-4171-90f6-d77d3c680681"
	query := configureJournalQuery(new(gocql.Query), host)
	serial, ok := query.GetSerialConsistency()
	if query.GetHostID() != host || query.GetConsistency() != gocql.All || !ok || serial != gocql.Serial || query.IsIdempotent() {
		t.Fatal("control query lost deterministic routing or SERIAL/ALL safety")
	}
	query.Consistency(gocql.Serial)
	if query.GetHostID() != host || query.GetConsistency() != gocql.Serial || query.IsIdempotent() {
		t.Fatal("linearizable read lost pinned no-replay policy")
	}
}

func TestJournalDriverDistinguishesNullTTLFromExpiredZero(t *testing.T) {
	info := gocql.NewNativeType(4, gocql.TypeInt, "")
	var ttl *int
	if err := gocql.Unmarshal(info, nil, &ttl); err != nil || ttl != nil {
		t.Fatalf("NULL TTL became expiration: %v", err)
	}
	encoded, err := gocql.Marshal(info, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := gocql.Unmarshal(info, encoded, &ttl); err != nil || ttl == nil || *ttl != 0 {
		t.Fatalf("expired non-null TTL became absent: %v", err)
	}
	if err := gocql.Unmarshal(info, nil, &ttl); err != nil || ttl != nil {
		t.Fatalf("reused destination retained prior TTL: %v", err)
	}
}

func TestJournalTransitionsRejectMixedSnapshotProvenance(t *testing.T) {
	j, store, scope := journalFixture(t)
	state, err := j.read(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	claim := journalCreateClaim(t, "0")
	other := &journal{keyspace: "Other", store: store}
	writes := store.writes
	if _, err := other.claim(t.Context(), state, claim); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("different keyspace snapshot claimed: %v", err)
	}
	wrong := state
	wrong.controlScope = strings.Repeat("f", 64)
	if _, err := j.claim(t.Context(), wrong, claim); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("different logical scope claimed: %v", err)
	}
	if store.writes != writes {
		t.Fatal("mixed provenance reached claim LWT")
	}
	reserved, err := j.claim(t.Context(), state, claim)
	if err != nil {
		t.Fatal(err)
	}
	writes = store.writes
	if _, err := other.finish(t.Context(), reserved, claim.Token); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("different keyspace snapshot finalized: %v", err)
	}
	wrong = reserved
	wrong.controlScope = strings.Repeat("f", 64)
	if _, err := j.finish(t.Context(), wrong, claim.Token); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("different logical scope finalized: %v", err)
	}
	if store.writes != writes {
		t.Fatal("mixed provenance reached completion LWT")
	}
	if _, err := j.finish(t.Context(), reserved, claim.Token); err != nil {
		t.Fatal(err)
	}
}

func TestJournalConcurrentFinalizersConfirmOneExactSuccessor(t *testing.T) {
	j, store, scope := journalFixture(t)
	state, err := j.read(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	claim := journalCreateClaim(t, "0")
	reserved, err := j.claim(t.Context(), state, claim)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() { <-start; _, err := j.finish(t.Context(), reserved, claim.Token); results <- err }()
	}
	close(start)
	var failed []error
	for range 2 {
		if err := <-results; err != nil {
			failed = append(failed, err)
		}
	}
	if len(failed) > 0 {
		t.Fatalf("same-claim finalizers failed: %v", failed)
	}
	live, err := j.read(t.Context(), scope)
	if err != nil || live.Revision != 2 || live.Claim != nil || len(live.Applied) != 1 || len(live.Tables) != 1 || store.writes != 4 {
		t.Fatalf("concurrent completion changed more than one revision: %+v writes=%d err=%v", live, store.writes, err)
	}
}

func TestJournalFinalizationRejectsDifferentValidSuccessorAtSameRevision(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		t.Run(map[bool]string{false: "definite conflict", true: "uncertain reply"}[ambiguous], func(t *testing.T) {
			j, store, scope := journalFixture(t)
			state, err := j.read(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			claim := journalCreateClaim(t, "0")
			reserved, err := j.claim(t.Context(), state, claim)
			if err != nil {
				t.Fatal(err)
			}
			other, err := completedJournal(reserved, claim.Token)
			if err != nil {
				t.Fatal(err)
			}
			other.Tables[0].ID = "897ec055-1cc7-4156-ac77-c1175c8b8326"
			row, err := encodeJournal(other)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeJournal(row); err != nil {
				t.Fatalf("counterfeit fixture is not valid state: %v", err)
			}
			store.row = &row
			if ambiguous {
				store.casErr = errors.New("private lost response")
			}
			writes := store.writes
			_, err = j.finish(t.Context(), reserved, claim.Token)
			if ambiguous {
				if !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
					t.Fatalf("different state resolved uncertain completion: %v", err)
				}
			} else if !errors.Is(err, migrate.ErrPlanChanged) {
				t.Fatalf("same revision accepted different ownership: %v", err)
			}
			if store.writes != writes+1 || *store.row != row {
				t.Fatal("completion retry overwrote different state")
			}
		})
	}
}
