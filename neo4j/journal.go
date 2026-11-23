// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

// ErrControlState means the protected journal is absent, incompatible or corrupt.
// Only explicit Initialize can bootstrap a fresh journal.
var ErrControlState = errors.New("Neo4j migration control state is absent or inconsistent")

// Journal provides catalog-independent bootstrap and recovery of the protected
// control state. It never plans or dispatches application Cypher. The driver
// remains caller-owned; construction validates configuration without dialing.
type Journal struct {
	control Runner
}

// NewJournal opens the control API without reading migration files or making a
// database request. Every operation freshly verifies the physical database and
// protected journal; recovery uses its recorded typed statement and witness.
func NewJournal(driver bolt.Driver, database string) (*Journal, error) {
	g, err := newGraph(driver, database)
	if err != nil {
		return nil, err
	}
	return &Journal{control: Runner{graph: g}}, nil
}

func (j *Journal) controller() *Runner {
	if j == nil {
		return nil
	}
	return &j.control
}

// Initialize explicitly bootstraps the same protected state used by Runner.
func (j *Journal) Initialize(ctx context.Context) error {
	return j.controller().Initialize(ctx)
}

// InspectClaim reads the unresolved claim and its exact schema evidence.
func (j *Journal) InspectClaim(ctx context.Context) (*ClaimStatus, error) {
	return j.controller().InspectClaim(ctx)
}

// Resume finalizes a proved success or cancellation without replaying Cypher.
func (j *Journal) Resume(ctx context.Context) error {
	return j.controller().Resume(ctx)
}

// CancelClaim fences only the specifically named active claim. It never runs
// its application statement or infers cancellation from missing evidence.
func (j *Journal) CancelClaim(ctx context.Context, token string) error {
	return j.controller().CancelClaim(ctx, token)
}

const (
	controlConstraint = "gomigrate_control_key"
	controlKey        = "history"
	maxJournalBytes   = 16 << 20
	maxJournalEvents  = 100000
	// Three SHA-256 strings, two tokens and the closed event field names
	// already exceed this floor, before any typed schema command is present.
	minJournalEventBytes = 384
	maxJournalEventBytes = maxFileBytes + 8192
	controlRead          = "MATCH (n:GoMigrateControl) WITH n LIMIT 2 RETURN n.key = $key AS keyMatches, size(keys(n)) = 3 AND all(k IN keys(n) WHERE k IN ['key', 'payload', 'events']) AS fieldsMatch, CASE WHEN n.events IS :: INTEGER AND n.events >= 0 AND n.events <= $events THEN n.events ELSE null END AS eventCount, CASE WHEN n.events IS :: INTEGER AND n.events >= 0 AND n.events <= $events AND n.payload IS :: STRING AND size(n.payload) <= $bytes AND n.payload =~ $ascii THEN n.payload ELSE null END AS payload"
	controlLock          = "MATCH (n:GoMigrateControl {key: $key}) SET n._lock = true REMOVE n._lock"
	controlSave          = "MATCH (n:GoMigrateControl {key: $key}) SET n.payload = $payload, n.events = $events"
	controlMerge         = "MERGE (n:GoMigrateControl {key: $key}) ON CREATE SET n.payload = $payload, n.events = 0"
)

type journalEvent struct {
	Kind, Token, Predecessor, Direction, Version, Checksum string
	Before, Target                                         string
	Statement                                              Statement
}

type controlState struct {
	Format   int
	Identity string
	Target   string
	Witness  string
	Events   controlEvents
	digest   string
}

// Decode one bounded, structurally valid event at a time. Checking the count
// after unmarshalling an arbitrary []journalEvent would allow tiny corrupt
// objects to amplify a bounded payload into a much larger allocation.
type controlEvents []journalEvent

func (events *controlEvents) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte("null")) {
		*events = nil
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('[') {
		return ErrControlState
	}
	var raw json.RawMessage
	var out controlEvents
	for decoder.More() {
		if len(out) >= maxJournalEvents || decoder.Decode(&raw) != nil || len(raw) < minJournalEventBytes || len(raw) > maxJournalEventBytes {
			return ErrControlState
		}
		var event journalEvent
		if json.Unmarshal(raw, &event) != nil || validEvent(event, event.Target) != nil {
			return ErrControlState
		}
		out = append(out, event)
	}
	if end, err := decoder.Token(); err != nil || end != json.Delim(']') {
		return ErrControlState
	}
	*events = out
	return nil
}

func randomToken() (string, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", errors.New("Neo4j migration identity generation failed")
	}
	return hex.EncodeToString(token[:]), nil
}

func (s controlState) pending() *journalEvent {
	if len(s.Events)%2 == 0 {
		return nil
	}
	return &s.Events[len(s.Events)-1]
}

func (s controlState) termination(token string) *journalEvent {
	for i := 1; i < len(s.Events); i += 2 {
		if s.Events[i].Token == token {
			return &s.Events[i]
		}
	}
	return nil
}

func readControl(ctx context.Context, tx graphTx, target string, optional bool) (controlState, error) {
	if !objectFingerprint.MatchString(target) {
		return controlState{}, migrate.ErrApprovalTarget
	}
	if err := controlShape(ctx, tx, false); err != nil {
		return controlState{}, err
	}
	rows, err := tx.rows(ctx, controlRead, map[string]any{"key": controlKey, "bytes": int64(maxJournalBytes), "events": int64(maxJournalEvents), "ascii": `^[\x00-\x7f]*$`})
	if err != nil {
		return controlState{}, err
	}
	if optional && len(rows) == 0 {
		return controlState{}, nil
	}
	if len(rows) != 1 {
		return controlState{}, ErrControlState
	}
	key, keyOK := schemaValue(rows[0], "keyMatches")
	fields, fieldsOK := schemaValue(rows[0], "fieldsMatch")
	payload, payloadOK := schemaValue(rows[0], "payload")
	text, textOK := payload.(string)
	countValue, countOK := schemaValue(rows[0], "eventCount")
	count, countType := countValue.(int64)
	if !keyOK || key != true || !fieldsOK || fields != true || !payloadOK || !textOK || len(text) > maxJournalBytes {
		return controlState{}, ErrControlState
	}
	state, err := decodeControl(text)
	if err != nil {
		return controlState{}, err
	}
	if !countOK || !countType || count < 0 || count > maxJournalEvents || int64(len(state.Events)) != count {
		return controlState{}, ErrControlState
	}
	if state.Target != target {
		return controlState{}, migrate.ErrPlanChanged
	}
	return state, nil
}

func decodeControl(text string) (controlState, error) {
	var state controlState
	if len(text) > maxJournalBytes || json.Unmarshal([]byte(text), &state) != nil {
		return controlState{}, ErrControlState
	}
	canonical, err := json.Marshal(state)
	// Our writer emits one canonical closed representation. This also rejects
	// duplicate/unknown JSON fields, alternative numeric types and trailing data.
	if err != nil || string(canonical) != text || state.Format != 1 || !witnessToken.MatchString(state.Identity) || !markerToken.MatchString(state.Witness) || state.Identity == state.Witness || !objectFingerprint.MatchString(state.Target) || len(state.Events) > maxJournalEvents {
		return controlState{}, ErrControlState
	}
	if len(state.Events) == 0 && !witnessToken.MatchString(state.Witness) {
		return controlState{}, ErrControlState
	}
	used := map[string]bool{state.Identity: true}
	current := ""
	for i := range state.Events {
		event := state.Events[i]
		if event.Target != state.Target {
			return controlState{}, ErrControlState
		}
		if i%2 == 0 {
			if event.Kind != "claim" || used[event.Token] || event.Token == event.Predecessor || i > 0 && event.Predecessor != current {
				return controlState{}, ErrControlState
			}
			if i == 0 {
				if used[event.Predecessor] || !witnessToken.MatchString(event.Predecessor) {
					return controlState{}, ErrControlState
				}
				used[event.Predecessor] = true
			}
			used[event.Token] = true
			current = event.Predecessor
		} else {
			claim := state.Events[i-1]
			if event.Kind != "complete" && event.Kind != "cancel" {
				return controlState{}, ErrControlState
			}
			claim.Kind = event.Kind
			if !sameEvent(claim, event) {
				return controlState{}, ErrControlState
			}
			current = event.Token
			if event.Kind == "cancel" {
				current = cancellationToken(state.Identity, event.Token)
				if current == "" || used[current] {
					return controlState{}, ErrControlState
				}
				used[current] = true
			}
		}
	}
	if len(state.Events) > 0 && state.Witness != current {
		return controlState{}, ErrControlState
	}
	if _, err := controlApplied(state); err != nil {
		return controlState{}, err
	}
	sum := sha256.Sum256(canonical)
	state.digest = hex.EncodeToString(sum[:])
	return state, nil
}

func validEvent(event journalEvent, target string) error {
	if (event.Kind != "claim" && event.Kind != "complete" && event.Kind != "cancel") || !witnessToken.MatchString(event.Token) || !markerToken.MatchString(event.Predecessor) || (event.Direction != "up" && event.Direction != "down") || len(event.Version) > 128 || !numericVersion.MatchString(event.Version) || source.Canonical(event.Version) != event.Version || !objectFingerprint.MatchString(event.Checksum) || !objectFingerprint.MatchString(event.Before) || !objectFingerprint.MatchString(event.Target) || event.Target != target {
		return ErrControlState
	}
	if len(event.Statement.Cypher) > maxFileBytes {
		return ErrControlState
	}
	compiled, err := compileStatement([]byte(event.Statement.Cypher))
	if err != nil || !sameStatement(compiled, event.Statement) {
		return ErrControlState
	}
	if event.Direction == "up" {
		sum := sha256.Sum256([]byte(compiled.Cypher))
		if hex.EncodeToString(sum[:]) != event.Checksum {
			return ErrControlState
		}
	}
	return nil
}

func sameStatement(a, b Statement) bool {
	return a.Kind == b.Kind && a.Name == b.Name && a.Label == b.Label && a.Cypher == b.Cypher && slices.Equal(a.Properties, b.Properties)
}

func sameEvent(a, b journalEvent) bool {
	return a.Kind == b.Kind && a.Token == b.Token && a.Predecessor == b.Predecessor && a.Direction == b.Direction && a.Version == b.Version && a.Checksum == b.Checksum && a.Before == b.Before && a.Target == b.Target && sameStatement(a.Statement, b.Statement)
}

func controlApplied(state controlState) ([]journalEvent, error) {
	var applied []journalEvent
	for i := 0; i < len(state.Events); i += 2 {
		event := state.Events[i]
		completed := i+1 < len(state.Events) && state.Events[i+1].Kind == "complete"
		if event.Direction == "up" {
			if len(applied) > 0 && source.Compare(applied[len(applied)-1].Version, event.Version) >= 0 {
				return nil, ErrControlState
			}
			if completed {
				applied = append(applied, event)
			}
		} else {
			if len(applied) == 0 || applied[len(applied)-1].Version != event.Version || applied[len(applied)-1].Checksum != event.Checksum {
				return nil, ErrControlState
			}
			if completed {
				applied = applied[:len(applied)-1]
			}
		}
	}
	return applied, nil
}

func controlShape(ctx context.Context, tx graphTx, absentOK bool) error {
	obj, err := inspectNamedSchema(ctx, tx, controlConstraint, true)
	if err != nil {
		return err
	}
	if !obj.Exists && absentOK {
		return nil
	}
	if !validControlShape(obj) {
		return ErrControlState
	}
	return nil
}

func validControlShape(obj schemaObject) bool {
	return obj.Exists && obj.Type == "UNIQUENESS" && obj.EntityType == "NODE" && obj.Label == witnessLabel && slices.Equal(obj.Properties, []string{"key"}) && obj.OwnedIndex == controlConstraint && obj.Provider == "range-1.0" && obj.State == "ONLINE"
}

func saveControl(ctx context.Context, tx graphTx, state controlState) error {
	payload, err := json.Marshal(state)
	if err != nil || len(payload) > maxJournalBytes || len(state.Events) > maxJournalEvents {
		return ErrControlState
	}
	return tx.exec(ctx, controlSave, map[string]any{"key": controlKey, "payload": string(payload), "events": int64(len(state.Events))})
}

func addClaim(state controlState, event journalEvent) (controlState, error) {
	if state.pending() != nil || len(state.Events)+2 > maxJournalEvents || event.Kind != "claim" || event.Predecessor != state.Witness || event.Token == state.Identity || event.Token == state.Witness {
		return controlState{}, ErrControlState
	}
	if err := validEvent(event, state.Target); err != nil {
		return controlState{}, err
	}
	cancellation := cancellationToken(state.Identity, event.Token)
	for _, prior := range state.Events {
		if prior.Token == event.Token || prior.Predecessor == event.Token || prior.Kind == "cancel" && cancellationToken(state.Identity, prior.Token) == cancellation {
			return controlState{}, ErrControlState
		}
	}
	n := len(state.Events)
	events := make(controlEvents, n+2)
	copy(events, state.Events)
	events[n] = event
	state.Events = events[: n+1 : n+1]
	// Reserve the complete record before committing the claim: capacity alone
	// must never prevent recovery of a dispatched schema transaction.
	complete := event
	complete.Kind = "complete"
	reserved := state
	// Separate slice views share one private allocation. The returned pending
	// view cannot grow into the reserved termination slot.
	events[n+1] = complete
	reserved.Events = events[: n+2 : n+2]
	reserved.Witness = event.Token
	payload, err := json.Marshal(reserved)
	if err != nil || len(payload) > maxJournalBytes {
		return controlState{}, ErrControlState
	}
	// Only Kind and Witness differ for cancellation. Both are validated ASCII
	// without JSON escapes, so their byte-length delta is exact. Reserve either
	// outcome without serializing/copying the entire retained history again.
	if cancellation == "" || cancellationBytes(len(payload), event.Token, cancellation) > maxJournalBytes {
		return controlState{}, ErrControlState
	}
	return state, nil
}

func cancellationBytes(completionBytes int, success, cancellation string) int {
	return completionBytes + len(cancellation) - len(success) + len("cancel") - len("complete")
}

type claimError struct{ cause error }

func (e claimError) Error() string {
	return "Neo4j migration has an unresolved claim. Inspect the witness and schema before choosing recovery or explicit claim cancellation"
}

func (e claimError) Unwrap() []error {
	return []error{migrate.ErrDirty, e.cause}
}

func unresolved(cause error) error {
	if cause == nil {
		cause = ErrControlState
	}
	return claimError{cause}
}

func controlReadError(err error) error {
	return fmt.Errorf("Neo4j migration journal cannot authorize execution: %w", errors.Join(migrate.ErrApprovalTarget, err))
}
