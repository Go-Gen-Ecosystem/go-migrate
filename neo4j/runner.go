// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

// Runner executes one approved native schema statement at a time. The driver
// remains caller-owned. Initialize is an explicit operator bootstrap; Plan and
// Status never create control state. Explicit transactions are never retried.
type Runner struct {
	graph   graph
	catalog *Catalog
	scope   string
}

// NewRunner loads the bounded native catalog without contacting the database.
func NewRunner(driver bolt.Driver, database string, migrations fs.FS) (*Runner, error) {
	g, err := newGraph(driver, database)
	if err != nil {
		return nil, err
	}
	catalog, err := ParseCatalog(migrations)
	if err != nil {
		return nil, err
	}
	return &Runner{graph: g, catalog: catalog, scope: g.planScope()}, nil
}

// Plan binds the next Up or last applied Down to physical database identity,
// control identity/revision, both catalog directions and actual schema identity.
// Empty Version means there is no next Up migration.
type Plan struct {
	ID, Version, Description, Checksum, Source, Cypher string
	Direction                                          migrate.Direction
}

type prepared struct {
	plan   Plan
	state  controlState
	before string
	st     Statement
}

var errBootstrapIncomplete = errors.New("Neo4j bootstrap stage has not committed")

func bootstrapConstraintReady(ctx context.Context, tx graphTx) error {
	indexes, constraints, err := readNamedSchema(ctx, tx, controlConstraint)
	if err != nil {
		return err
	}
	obj, err := namedSchemaEvidence(indexes, constraints, controlConstraint, true)
	if err == nil {
		if !obj.Exists {
			return errBootstrapIncomplete
		}
		if validControlShape(obj) {
			return nil
		}
		if obj.State == "POPULATING" {
			obj.State = "ONLINE"
			if validControlShape(obj) {
				return errBootstrapIncomplete
			}
		}
		err = ErrControlState
	}
	if bootstrapConstraintPublishing(indexes, constraints) {
		return errBootstrapIncomplete
	}
	return err
}

// SHOW statements have separate read-committed schema views. Diagnose only a
// strict control-metadata failure; complete valid pairs take the ordinary path.
func bootstrapConstraintPublishing(indexes, constraints []*bolt.Record) bool {
	if len(indexes) == 0 && len(constraints) == 1 {
		con, owner, err := readConstraint(constraints[0], controlConstraint, true)
		return err == nil && owner == controlConstraint && expectedControlKey(con)
	}
	if len(indexes) != 1 {
		return false
	}
	idx, owner, err := readIndex(indexes[0], controlConstraint, true)
	if err != nil || !expectedControlKey(idx) || idx.State == "FAILED" {
		return false
	}
	if len(constraints) == 0 {
		return owner == "" || owner == controlConstraint
	}
	// Neo4j can publish the backing index before its nullable owner field.
	// An explicit different owner is affirmative conflict, never incomplete.
	if len(constraints) != 1 || owner != "" {
		return false
	}
	con, owned, err := readConstraint(constraints[0], controlConstraint, true)
	return err == nil && owned == controlConstraint && expectedControlKey(con)
}

func expectedControlKey(obj schemaObject) bool {
	return obj.Label == witnessLabel && slices.Equal(obj.Properties, []string{"key"})
}

func (r *Runner) valid(ctx context.Context) error {
	if err := r.validControl(ctx); err != nil {
		return err
	}
	if r.catalog == nil {
		return migrate.ErrInvalidArgument
	}
	return ctx.Err()
}

func (r *Runner) validControl(ctx context.Context) error {
	if ctx == nil || r == nil || r.graph == nil {
		return migrate.ErrInvalidArgument
	}
	return ctx.Err()
}

// Initialize creates the protected uniqueness constraint, a shared random
// control identity and initial witness. It never recreates a consumed witness.
// Concurrent initializers converge through the unique singleton key.
func (r *Runner) Initialize(ctx context.Context) error {
	if err := r.validControl(ctx); err != nil {
		return err
	}
	scoped := *r
	scoped.graph = &bootstrapGraph{graph: r.graph}
	return scoped.initialize(ctx)
}

// Every bootstrap phase, including error reconciliation, must remain on the
// physical database observed by the initial preflight.
type bootstrapGraph struct {
	graph
	target string
}

func (g *bootstrapGraph) bind(fn func(graphTx, string) error) func(graphTx, string) error {
	return func(tx graphTx, target string) error {
		if !objectFingerprint.MatchString(target) {
			return migrate.ErrApprovalTarget
		}
		if g.target == "" {
			g.target = target
		} else if g.target != target {
			return migrate.ErrPlanChanged
		}
		return fn(tx, target)
	}
}

func (g *bootstrapGraph) read(ctx context.Context, fn func(graphTx, string) error) error {
	return g.graph.read(ctx, g.bind(fn))
}

func (g *bootstrapGraph) write(ctx context.Context, fn func(graphTx, string) error) error {
	return g.graph.write(ctx, g.bind(fn))
}

func (r *Runner) initialize(ctx context.Context) error {
	// Close the read-only preflight before requesting schema writes. Upgrading
	// a transaction that inspected data/schema can deadlock another initializer
	// trying to perform the same schema transition.
	createConstraint := false
	preflight := r.graph.read(ctx, func(tx graphTx, _ string) error {
		obj, err := inspectNamedSchema(ctx, tx, controlConstraint, true)
		if err != nil {
			return err
		}
		if obj.Exists {
			return controlShape(ctx, tx, false)
		}
		rows, err := tx.rows(ctx, "MATCH (n:GoMigrateControl) RETURN count(n) AS count", nil)
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return ErrControlState
		}
		count, ok := schemaValue(rows[0], "count")
		if !ok || count != int64(0) {
			// A concurrent initializer may have finished after our first read.
			return controlShape(ctx, tx, false)
		}
		if err := controlNamespace(ctx, tx, []string{controlConstraint}); err != nil {
			return err
		}
		createConstraint = true
		return nil
	})
	constraintReady := func(attempt context.Context, tx graphTx, _ string) error {
		return bootstrapConstraintReady(attempt, tx)
	}
	if preflight != nil {
		if err := r.observeBootstrap(ctx, "control preflight", preflight, constraintReady); err != nil {
			return err
		}
		createConstraint = false
	}
	if createConstraint {
		if err := r.bootstrapStage(ctx, "control constraint", func(tx graphTx, _ string) error {
			return tx.exec(ctx, "CREATE CONSTRAINT gomigrate_control_key IF NOT EXISTS FOR (n:GoMigrateControl) REQUIRE n.key IS UNIQUE", nil)
		}, constraintReady); err != nil {
			return err
		}
	}
	identity, err := randomToken()
	if err != nil {
		return err
	}
	witness, err := randomToken()
	if err != nil {
		return err
	}
	if err := r.bootstrapStage(ctx, "journal singleton", func(tx graphTx, target string) error {
		state, err := readControl(ctx, tx, target, true)
		if err != nil {
			return err
		}
		if state.Identity != "" {
			return nil
		}
		if err := controlNamespace(ctx, tx, []string{controlConstraint}); err != nil {
			return err
		}
		state = controlState{Format: 1, Identity: identity, Target: target, Witness: witness}
		payload, err := json.Marshal(state)
		if err != nil {
			return ErrControlState
		}
		if err := tx.exec(ctx, controlMerge, map[string]any{"key": controlKey, "payload": string(payload)}); err != nil {
			return err
		}
		_, err = readControl(ctx, tx, target, false)
		return err
	}, func(attempt context.Context, tx graphTx, target string) error {
		state, err := readControl(attempt, tx, target, true)
		if err != nil {
			return err
		}
		if state.Identity == "" {
			return errBootstrapIncomplete
		}
		return nil
	}); err != nil {
		return err
	}
	var genesisState controlState
	if err := r.graph.read(ctx, func(tx graphTx, target string) error {
		var err error
		genesisState, err = readControl(ctx, tx, target, false)
		return err
	}); err != nil {
		return fmt.Errorf("Neo4j bootstrap genesis preflight failed: %w", err)
	}
	// A collision during initial index creation is resolved only by inspecting
	// the exact shared genesis witness in a fresh transaction, never by replay.
	return r.bootstrapStage(ctx, "genesis witnesses", func(tx graphTx, _ string) error {
		// Keep data reads out of the schema-write transaction. A stale snapshot
		// cannot resurrect a witness: STRICT permanent genesis creation fences it.
		state := genesisState
		if err := controlNamespace(ctx, tx, markerNames(state)); err != nil {
			return err
		}
		genesis, err := inspectGenesis(ctx, tx, state.Identity)
		if err != nil {
			return err
		}
		if genesis {
			return validateMarkers(ctx, tx, state)
		}
		if len(state.Events) != 0 {
			return ErrControlState
		}
		// The permanent genesis marker prevents a delayed initializer from
		// recreating an initial witness that a later migration already consumed.
		return bootstrapGenesis(ctx, tx, state.Identity, state.Witness)
	}, func(attempt context.Context, tx graphTx, target string) error {
		state, err := readControl(attempt, tx, target, false)
		if err != nil {
			return err
		}
		genesis, err := inspectGenesis(attempt, tx, state.Identity)
		if err != nil {
			return err
		}
		if !genesis && len(state.Events) == 0 {
			if err := controlNamespace(attempt, tx, markerNames(state)); err != nil {
				return err
			}
			rotating, err := inspectWitness(attempt, tx, state.Witness)
			if err != nil {
				return err
			}
			if !rotating {
				return errBootstrapIncomplete
			}
		}
		return validateMarkers(attempt, tx, state)
	})
}

// A schema/name or MERGE conflict can mean a peer won this bootstrap stage.
// Observe only that stage's exact postcondition on fresh writer transactions;
// never retry its write or advance on merely compatible partial evidence.
func (r *Runner) bootstrapStage(ctx context.Context, phase string, change func(graphTx, string) error, verify func(context.Context, graphTx, string) error) error {
	err := r.graph.write(ctx, change)
	if err == nil {
		return nil
	}
	return r.observeBootstrap(ctx, phase, err, verify)
}

func (r *Runner) observeBootstrap(ctx context.Context, phase string, err error, verify func(context.Context, graphTx, string) error) error {
	err = fmt.Errorf("Neo4j bootstrap %s failed: %w", phase, err)
	observation, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		if cause := ctx.Err(); cause != nil {
			return errors.Join(err, cause)
		}
		observed := r.graph.read(observation, func(tx graphTx, target string) error { return verify(observation, tx, target) })
		if observed == nil {
			return nil
		}
		if !errors.Is(observed, errBootstrapIncomplete) {
			if cause := ctx.Err(); cause != nil {
				return errors.Join(err, cause)
			}
			return errors.Join(err, fmt.Errorf("Neo4j bootstrap observation failed: %w", observed))
		}
		select {
		case <-observation.Done():
			if cause := ctx.Err(); cause != nil {
				return errors.Join(err, cause)
			}
			return err
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func controlNamespace(ctx context.Context, tx graphTx, allowed []string) error {
	for _, query := range []string{
		"SHOW INDEXES YIELD name, labelsOrTypes WHERE (name STARTS WITH 'gomigrate_' OR 'GoMigrateControl' IN labelsOrTypes) AND NOT name IN $allowed RETURN name LIMIT 1",
		"SHOW CONSTRAINTS YIELD name, labelsOrTypes WHERE (name STARTS WITH 'gomigrate_' OR 'GoMigrateControl' IN labelsOrTypes) AND NOT name IN $allowed RETURN name LIMIT 1",
	} {
		rows, err := tx.rows(ctx, query, map[string]any{"allowed": allowed})
		if err != nil {
			return err
		}
		if len(rows) != 0 {
			return ErrControlState
		}
	}
	return nil
}

func markerNames(state controlState) []string {
	names := []string{controlConstraint, genesisName(state.Identity), witnessPrefix + state.Witness}
	if claim := state.pending(); claim != nil {
		names = append(names, witnessPrefix+claim.Token, witnessPrefix+cancellationToken(state.Identity, claim.Token))
	}
	return names
}

func validateMarkers(ctx context.Context, tx graphTx, state controlState) error {
	if err := controlNamespace(ctx, tx, markerNames(state)); err != nil {
		return err
	}
	genesis, err := inspectGenesis(ctx, tx, state.Identity)
	if err != nil {
		return err
	}
	if !genesis {
		return ErrControlState
	}
	previous, err := inspectWitness(ctx, tx, state.Witness)
	if err != nil {
		return err
	}
	if claim := state.pending(); claim != nil {
		next, err := inspectWitness(ctx, tx, claim.Token)
		if err != nil {
			return err
		}
		canceled, err := inspectWitness(ctx, tx, cancellationToken(state.Identity, claim.Token))
		if err != nil {
			return err
		}
		count := 0
		for _, exists := range []bool{previous, next, canceled} {
			if exists {
				count++
			}
		}
		if count != 1 {
			return ErrControlState
		}
	} else if !previous {
		return ErrControlState
	}
	return nil
}

// Plan reads an approval without modifying the journal or schema.
func (r *Runner) Plan(ctx context.Context, direction migrate.Direction) (Plan, error) {
	if err := r.valid(ctx); err != nil {
		return Plan{}, err
	}
	if direction != migrate.Up && direction != migrate.Down {
		return Plan{}, migrate.ErrInvalidArgument
	}
	var p prepared
	err := r.graph.read(ctx, func(tx graphTx, target string) error {
		var err error
		p, err = r.prepare(ctx, tx, target, direction)
		return err
	})
	return p.plan, err
}

func (r *Runner) prepare(ctx context.Context, tx graphTx, target string, direction migrate.Direction) (prepared, error) {
	if direction != migrate.Up && direction != migrate.Down {
		return prepared{}, migrate.ErrInvalidArgument
	}
	state, err := readControl(ctx, tx, target, false)
	if err != nil {
		return prepared{}, controlReadError(err)
	}
	if state.pending() != nil {
		return prepared{}, unresolved(nil)
	}
	if err := validateMarkers(ctx, tx, state); err != nil {
		return prepared{}, err
	}
	applied, err := r.applied(state)
	if err != nil {
		return prepared{}, err
	}
	p := prepared{state: state, plan: Plan{Direction: direction}}
	i := applied
	if direction == migrate.Down {
		if applied == 0 {
			return prepared{}, migrate.ErrNotEnoughApplied
		}
		i--
	}
	if i < len(r.catalog.migrations) {
		migration := r.catalog.migrations[i]
		pair := r.catalog.statements[migration.Version]
		p.st = pair.up
		p.plan.Source = migration.UpFile
		if direction == migrate.Down {
			if !migration.Reversible {
				return prepared{}, migrate.ErrIrreversible
			}
			p.st, p.plan.Source = pair.down, migration.DownFile
		}
		obj, err := inspectStatement(ctx, tx, p.st)
		if err != nil {
			return prepared{}, err
		}
		if err := validateSchemaBefore(p.st, obj); err != nil {
			return prepared{}, err
		}
		p.before = schemaFingerprint(obj)
		p.plan.Version, p.plan.Description, p.plan.Checksum = migration.Version, migration.Description, migration.Checksum
		p.plan.Cypher = p.st.Cypher
	}
	// Includes Down even for an Up approval and includes all catalog entries,
	// preventing a stale authoring snapshot from changing future history order.
	bindings := struct {
		Domain                                      string
		Scope                                       string
		Identity, Target, Witness, Journal, Catalog string
		Revision                                    int
		Direction                                   migrate.Direction
		Before                                      string
	}{Domain: "go-migrate/neo4j/approval/v1", Scope: r.scope, Identity: state.Identity, Target: state.Target, Witness: state.Witness, Journal: state.digest, Catalog: r.catalog.digest, Revision: len(state.Events), Direction: direction, Before: p.before}
	encoded, _ := json.Marshal(bindings)
	hash := sha256.Sum256(encoded)
	p.plan.ID = hex.EncodeToString(hash[:])
	return p, nil
}

func (r *Runner) applied(state controlState) (int, error) {
	rows, err := controlApplied(state)
	if err != nil {
		return 0, err
	}
	for i, row := range rows {
		switch {
		case i >= len(r.catalog.migrations) || source.Compare(r.catalog.migrations[i].Version, row.Version) > 0:
			return 0, migrate.ErrMissingMigration
		case r.catalog.migrations[i].Version != row.Version:
			return 0, migrate.ErrOutOfOrder
		case r.catalog.migrations[i].Checksum != row.Checksum:
			return 0, migrate.ErrChecksumMismatch
		}
	}
	return len(rows), nil
}

// Execute consumes an exact approval by durably claiming the next transition,
// then moves the nonreusable witness and application schema in one schema
// transaction. An unresolved claim always requires inspection, never DDL replay.
func (r *Runner) Execute(ctx context.Context, direction migrate.Direction, expectedID string) (Plan, error) {
	if err := r.valid(ctx); err != nil {
		return Plan{}, err
	}
	if direction != migrate.Up && direction != migrate.Down {
		return Plan{}, migrate.ErrInvalidArgument
	}
	if !objectFingerprint.MatchString(expectedID) {
		return Plan{}, migrate.ErrPlanChanged
	}
	token, err := randomToken()
	if err != nil {
		return Plan{}, err
	}
	var p prepared
	var event journalEvent
	err = r.graph.write(ctx, func(tx graphTx, target string) error {
		// Inspect before touching any pre-existing control node, then acquire a
		// dependency lock and reread. The property expression serializes peers.
		initial, err := readControl(ctx, tx, target, false)
		if err != nil {
			return controlReadError(err)
		}
		if err := tx.exec(ctx, controlLock, map[string]any{"key": controlKey}); err != nil {
			return err
		}
		p, err = r.prepare(ctx, tx, target, direction)
		if err != nil {
			return errors.Join(migrate.ErrPlanChanged, err)
		}
		if initial.Identity != p.state.Identity || p.plan.ID != expectedID {
			return migrate.ErrPlanChanged
		}
		if p.plan.Version == "" {
			return nil
		}
		event = journalEvent{Kind: "claim", Token: token, Predecessor: p.state.Witness, Direction: direction.String(), Version: p.plan.Version, Checksum: p.plan.Checksum, Before: p.before, Target: target, Statement: p.st}
		state, err := addClaim(p.state, event)
		if err != nil {
			return err
		}
		return saveControl(ctx, tx, state)
	})
	if err != nil {
		if errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
			return Plan{}, unresolved(err)
		}
		return Plan{}, err
	}
	if p.plan.Version == "" {
		return p.plan, nil
	}
	err = r.graph.write(ctx, func(tx graphTx, target string) error {
		if target != event.Target {
			return migrate.ErrPlanChanged
		}
		return moveWitness(ctx, tx, event.Predecessor, event.Token, p.st, event.Before)
	})
	if err != nil {
		return Plan{}, unresolved(err)
	}
	if err := waitForOnline(ctx, func(attempt context.Context) error {
		return r.finishClaim(attempt, p.state.Identity, event, "complete")
	}); err != nil {
		return Plan{}, unresolved(err)
	}
	return p.plan, nil
}

// ClaimStatus is independent evidence for an outstanding durable claim. Ready
// requires the exact successor marker and the expected final ONLINE schema (or
// clean absence for a drop). Absence of a successor never permits replay.
type ClaimStatus struct {
	Version, Direction, Token, Predecessor string
	Statement                              Statement
	Witness, PredecessorExists, Ready      bool
	SchemaExists                           bool
	SchemaType, SchemaLabel, SchemaState   string
	SchemaProperties                       []string
	CancellationToken                      string
	CancellationWitness, CancellationReady bool
	populating                             bool
}

func claimEvidence(ctx context.Context, tx graphTx, identity string, event journalEvent) (*ClaimStatus, error) {
	next, err := inspectWitness(ctx, tx, event.Token)
	if err != nil {
		return nil, err
	}
	cancellation := cancellationToken(identity, event.Token)
	canceled, err := inspectWitness(ctx, tx, cancellation)
	if err != nil {
		return nil, err
	}
	previous, err := inspectWitness(ctx, tx, event.Predecessor)
	if err != nil {
		return nil, err
	}
	obj, err := inspectStatement(ctx, tx, event.Statement)
	if err != nil {
		return nil, err
	}
	statement := event.Statement
	statement.Properties = slices.Clone(statement.Properties)
	online := obj
	online.State = "ONLINE"
	populating := next && !previous && !canceled && obj.State == "POPULATING" && (event.Statement.Kind == CreateRangeIndex || event.Statement.Kind == CreateUniqueConstraint) && validateSchemaAfter(event.Statement, online) == nil
	return &ClaimStatus{Version: event.Version, Direction: event.Direction, Token: event.Token, Predecessor: event.Predecessor, Statement: statement, Witness: next, PredecessorExists: previous, Ready: next && !previous && !canceled && validateSchemaAfter(event.Statement, obj) == nil, SchemaExists: obj.Exists, SchemaType: obj.Type, SchemaLabel: obj.Label, SchemaState: obj.State, SchemaProperties: slices.Clone(obj.Properties), CancellationToken: cancellation, CancellationWitness: canceled, CancellationReady: canceled && !previous && !next && schemaFingerprint(obj) == event.Before && validateSchemaBefore(event.Statement, obj) == nil, populating: populating}, nil
}

// InspectClaim observes evidence without changing control state or schema.
func (r *Runner) InspectClaim(ctx context.Context) (*ClaimStatus, error) {
	if err := r.validControl(ctx); err != nil {
		return nil, err
	}
	var status *ClaimStatus
	err := r.graph.read(ctx, func(tx graphTx, target string) error {
		state, err := readControl(ctx, tx, target, false)
		if err != nil {
			return err
		}
		if err := validateMarkers(ctx, tx, state); err != nil {
			return err
		}
		if event := state.pending(); event != nil {
			status, err = claimEvidence(ctx, tx, state.Identity, *event)
		}
		return err
	})
	return status, err
}

func (r *Runner) finishClaim(ctx context.Context, identity string, event journalEvent, expected string) error {
	return r.graph.write(ctx, func(tx graphTx, target string) error {
		initial, err := readControl(ctx, tx, target, false)
		if err != nil {
			return err
		}
		if initial.Identity != identity || target != event.Target {
			return migrate.ErrPlanChanged
		}
		if err := tx.exec(ctx, controlLock, map[string]any{"key": controlKey}); err != nil {
			return err
		}
		state, err := readControl(ctx, tx, target, false)
		if err != nil {
			return err
		}
		if state.Identity != identity {
			return migrate.ErrPlanChanged
		}
		if err := validateMarkers(ctx, tx, state); err != nil {
			return err
		}
		if recorded := state.termination(event.Token); recorded != nil {
			terminated := event
			terminated.Kind = recorded.Kind
			if !sameEvent(*recorded, terminated) || expected != "" && terminated.Kind != expected {
				return migrate.ErrPlanChanged
			}
			return nil
		}
		claim := state.pending()
		if claim == nil || !sameEvent(*claim, event) {
			return migrate.ErrPlanChanged
		}
		evidence, err := claimEvidence(ctx, tx, identity, event)
		if err != nil {
			return err
		}
		termination := event
		witness := event.Token
		switch {
		case evidence.CancellationReady:
			termination.Kind = "cancel"
			witness = evidence.CancellationToken
		case evidence.Ready:
			termination.Kind = "complete"
		default:
			if evidence.populating && expected != "cancel" {
				return errIndexPopulating
			}
			return ErrControlState
		}
		if expected != "" && termination.Kind != expected {
			return migrate.ErrPlanChanged
		}
		state.Events = append(slices.Clone(state.Events), termination)
		state.Witness = witness
		return saveControl(ctx, tx, state)
	})
}

// Resume finalizes only a proved, already committed schema transition. It never
// submits DDL, recreates a predecessor or releases an unproved claim.
func (r *Runner) Resume(ctx context.Context) error {
	if err := r.validControl(ctx); err != nil {
		return err
	}
	var state controlState
	err := r.graph.read(ctx, func(tx graphTx, target string) error {
		var err error
		state, err = readControl(ctx, tx, target, false)
		if err != nil {
			return err
		}
		return validateMarkers(ctx, tx, state)
	})
	if err != nil {
		return err
	}
	claim := state.pending()
	if claim == nil {
		return nil
	}
	if err := waitForOnline(ctx, func(attempt context.Context) error { return r.finishClaim(attempt, state.Identity, *claim, "") }); err != nil {
		return unresolved(err)
	}
	return nil
}

// Status reports catalog and journal state without sending schema changes.
func (r *Runner) Status(ctx context.Context) (migrate.Status, error) {
	if err := r.valid(ctx); err != nil {
		return migrate.Status{}, err
	}
	var status migrate.Status
	err := r.graph.read(ctx, func(tx graphTx, target string) error {
		state, err := readControl(ctx, tx, target, false)
		if err != nil {
			return err
		}
		if err := validateMarkers(ctx, tx, state); err != nil {
			return err
		}
		applied, err := r.applied(state)
		if err != nil {
			return err
		}
		claim := state.pending()
		status.Dirty = claim != nil
		if applied > 0 {
			status.Current = r.catalog.migrations[applied-1].Version
		}
		for i, migration := range r.catalog.migrations {
			info := migrate.Info{Migration: migrate.Migration{Version: migration.Version, Description: migration.Description, Checksum: migration.Checksum, Source: migration.UpFile, Reversible: migration.Reversible}, State: migrate.StatePending}
			switch {
			case claim != nil && claim.Version == migration.Version:
				info.State = migrate.StateFailed
			case i < applied:
				info.State = migrate.StateApplied
			default:
				status.Pending++
			}
			status.Migrations = append(status.Migrations, info)
		}
		return nil
	})
	return status, err
}
