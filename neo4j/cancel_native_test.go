// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/neo4j"
)

type nativeCancelJournal struct {
	Identity, Witness string
	Events            []struct{ Kind, Token, Predecessor string }
}

func nativeCancelElement(t *testing.T, f nativeRunnerFixture) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rows, err := f.http.query(ctx, "MATCH(n:GoMigrateControl {key:'history'}) RETURN elementId(n) AS element", nil)
	if err != nil || len(rows) != 1 {
		t.Fatal("read exact owned control node identity failed")
	}
	return nativeCatalogString(t, rows[0], "element")
}

func nativeCancelJournalRead(t *testing.T, f nativeRunnerFixture, element string) (nativeCancelJournal, [32]byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// A node-by-element lookup needs no label/index schema lock, allowing an
	// independent operator to read the durable claim while schema DDL is live.
	rows, err := f.http.query(ctx, "MATCH(n) WHERE elementId(n)=$element RETURN n.payload AS payload,n.events AS events", map[string]any{"element": element})
	if err != nil || len(rows) != 1 {
		t.Fatal("independent owned journal read failed")
	}
	var payload string
	var count int
	var state nativeCancelJournal
	if json.Unmarshal(rows[0]["payload"], &payload) != nil || json.Unmarshal(rows[0]["events"], &count) != nil || json.Unmarshal([]byte(payload), &state) != nil || len(state.Identity) != 32 || len(state.Events) != count {
		t.Fatal("owned journal has incompatible cancellation evidence")
	}
	return state, sha256.Sum256([]byte(payload))
}

func nativeCancelExpectedToken(identity, claim string) string {
	digest := sha256.Sum256([]byte("go-migrate/neo4j/cancellation/v1\x00" + identity + "\x00" + claim))
	return "c" + hex.EncodeToString(digest[:16])
}

func nativeCancelMarkerCypher(token string) string {
	return "CREATE RANGE INDEX `gomigrate_witness_" + token + "` FOR (n:`GoMigrateControl`) ON (n.`w_" + token + "`)"
}

func nativeCancelMarker(t *testing.T, f nativeRunnerFixture, token string, exists bool) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rows, err := f.http.query(ctx, "SHOW INDEXES YIELD id,name,state,type,entityType,labelsOrTypes,properties,owningConstraint WHERE name=$name RETURN id,name,state,type,entityType,labelsOrTypes,properties,owningConstraint", map[string]any{"name": "gomigrate_witness_" + token})
	if err != nil {
		t.Fatal("independent cancellation marker read failed")
	}
	if !exists {
		if len(rows) != 0 {
			t.Fatal("unexpected cancellation marker exists")
		}
		return 0
	}
	if len(rows) != 1 {
		t.Fatal("exact cancellation marker missing")
	}
	row := rows[0]
	var id int64
	var labels, properties []string
	state := nativeCatalogString(t, row, "state")
	if json.Unmarshal(row["id"], &id) != nil || json.Unmarshal(row["labelsOrTypes"], &labels) != nil || json.Unmarshal(row["properties"], &properties) != nil || len(token) != 33 || token[0] != 'c' || state != "ONLINE" && state != "POPULATING" || nativeCatalogString(t, row, "type") != "RANGE" || nativeCatalogString(t, row, "entityType") != "NODE" || len(labels) != 1 || labels[0] != "GoMigrateControl" || len(properties) != 1 || properties[0] != "w_"+token || !bytes.Equal(row["owningConstraint"], []byte("null")) {
		t.Fatal("cancellation marker has incompatible physical metadata")
	}
	return id
}

func nativeCancelReleaseOriginal(t *testing.T, relay *nativeBoltRelay) {
	t.Helper()
	relay.releaseOriginal()
	select {
	case <-relay.originalDone:
	case <-time.After(5 * time.Second):
		t.Fatal("owned original schema transaction did not close")
	}
}

func nativeCancelFaultCall(t *testing.T, relay *nativeBoltRelay, call func(context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	result, done := make(chan error, 1), make(chan struct{})
	go func() { defer close(done); result <- call(ctx) }()
	t.Cleanup(func() {
		cancel()
		relay.releaseOriginal()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("owned cancellation worker did not terminate")
		}
	})
	select {
	case <-relay.hit:
	case err := <-result:
		select {
		case <-relay.hit:
			return err
		default:
			t.Fatal("cancellation ended before exact marker COMMIT fault")
		}
	case <-ctx.Done():
		t.Fatal("exact cancellation marker COMMIT was not observed")
	}
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		t.Fatal("faulted cancellation did not return")
	}
	return nil
}

func nativeCancelAssertClean(t *testing.T, f nativeRunnerFixture, runner *native.Runner, element, token string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	status, err := runner.Status(ctx)
	if err != nil || status.Dirty || status.Current != "" || status.Pending != 2 || len(status.Migrations) != 2 || status.Migrations[0].State != migrate.StatePending {
		t.Fatal("cancellation did not restore clean unchanged application history")
	}
	if claim, err := runner.InspectClaim(ctx); err != nil || claim != nil {
		t.Fatal("cancellation left an outstanding claim")
	}
	state, _ := nativeCancelJournalRead(t, f, element)
	if len(state.Events) != 2 || state.Events[0].Kind != "claim" || state.Events[1].Kind != "cancel" || state.Events[0].Token != token || state.Events[1].Token != token || state.Witness != nativeCancelExpectedToken(state.Identity, token) {
		t.Fatal("independent journal did not record cancellation of the original exact token")
	}
	nativeCancelMarker(t, f, state.Witness, true)
}

func TestNativeNeo4jCancelClaimFencesLiveOriginal(t *testing.T) {
	f := nativeRunnerSetup(t)
	files, index, _, label := nativeRunnerFiles(t, f)
	originalRelay := nativeBoltRelayStart(t, f.boltURL, nativeBoltHoldCommitRequest)
	original := nativeRunnerOpen(t, f, originalRelay.address(), files)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	if err := original.Initialize(ctx); err != nil {
		t.Fatal("initialize cancellation liveness fixture failed")
	}
	element := nativeCancelElement(t, f)
	plan := nativeRunnerPlan(t, original, migrate.Up)
	nativeRunnerApp(t, f, index, label, nil, false, false)
	originalRelay.arm(plan.Cypher)
	if err := nativeRunnerFaultExecute(t, original, originalRelay, plan); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatal("original held schema COMMIT did not retain unknown claim")
	}
	state, _ := nativeCancelJournalRead(t, f, element)
	if len(state.Events) != 1 || state.Events[0].Kind != "claim" {
		t.Fatal("original live schema transaction has no durable claim")
	}
	token := state.Events[0].Token
	operatorRelay := nativeBoltRelayStart(t, f.boltURL, nativeBoltLoseCommitReply)
	operatorRelay.watch(plan.Cypher) // Observe only; no fault is armed here.
	operator := nativeRunnerOpen(t, f, operatorRelay.address(), fstest.MapFS{})
	short, stop := context.WithTimeout(t.Context(), 300*time.Millisecond)
	early := operator.CancelClaim(short, token)
	stop()
	if early != nil && !errors.Is(early, migrate.ErrDirty) && !errors.Is(early, context.DeadlineExceeded) {
		t.Fatal("live original cancellation returned an unexpected classification")
	}
	if early == nil {
		// A cancellation may only finish here if its exclusive schema fence
		// won, terminating or following the original transaction's rollback.
		nativeCancelMarker(t, f, nativeCancelExpectedToken(state.Identity, token), true)
		nativeRunnerApp(t, f, index, label, nil, false, false)
		t.Log("operator cancellation won the exclusive fence before relay release")
	} else {
		t.Log("operator cancellation refused while original server transaction stayed live")
	}
	if originalRelay.count() != 1 || operatorRelay.watched() != 0 {
		t.Fatal("cancellation submitted or replayed application Cypher")
	}
	nativeCancelReleaseOriginal(t, originalRelay)
	nativeRunnerApp(t, f, index, label, nil, false, false)
	_, before := nativeCancelJournalRead(t, f, element)
	wrong := strings.Repeat("0", 32)
	if wrong == token {
		wrong = strings.Repeat("f", 32)
	}
	if err := operator.CancelClaim(ctx, wrong); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("wrong cancellation token was accepted")
	}
	if _, after := nativeCancelJournalRead(t, f, element); after != before {
		t.Fatal("wrong cancellation token changed the journal")
	}
	if early != nil {
		if err := operator.CancelClaim(ctx, token); err != nil {
			t.Fatal("explicit cancellation of rolled-back original failed")
		}
	}
	nativeCancelAssertClean(t, f, original, element, token)
	nativeRunnerApp(t, f, index, label, nil, false, false)
	if originalRelay.count() != 1 || operatorRelay.watched() != 0 {
		t.Fatal("completed cancellation executed application Cypher")
	}
	before = nativeRunnerControlHash(t, f)
	if _, err := original.Execute(ctx, migrate.Up, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("cancellation preserved an obsolete execution approval")
	}
	if nativeRunnerControlHash(t, f) != before {
		t.Fatal("obsolete approval mutated canceled journal")
	}
	fresh := nativeRunnerPlan(t, original, migrate.Up)
	if fresh.ID == plan.ID || fresh.Version != plan.Version {
		t.Fatal("cancellation failed to produce a fresh pending approval")
	}
	nativeRunnerExecute(t, original, fresh)
	nativeRunnerApp(t, f, index, label, []string{"lastName", "firstName"}, false, true)
	if originalRelay.count() != 2 || operatorRelay.watched() != 0 {
		t.Fatal("fresh approved execution or cancellation replay count differs")
	}
	before = nativeRunnerControlHash(t, f)
	physicalID := nativeRunnerApp(t, f, index, label, []string{"lastName", "firstName"}, false, true)
	if err := operator.CancelClaim(ctx, token); err != nil {
		t.Fatal("previously canceled exact token was not idempotent")
	}
	if nativeRunnerControlHash(t, f) != before || nativeRunnerApp(t, f, index, label, []string{"lastName", "firstName"}, false, true) != physicalID || originalRelay.count() != 2 || operatorRelay.watched() != 0 {
		t.Fatal("idempotent cancellation changed subsequent application or journal state")
	}
}

func TestNativeNeo4jCancelClaimRefusesCommittedOriginal(t *testing.T) {
	f := nativeRunnerSetup(t)
	files, index, _, label := nativeRunnerFiles(t, f)
	originalRelay := nativeBoltRelayStart(t, f.boltURL, nativeBoltLoseCommitReply)
	original := nativeRunnerOpen(t, f, originalRelay.address(), files)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	if err := original.Initialize(ctx); err != nil {
		t.Fatal("initialize committed-original cancellation fixture failed")
	}
	plan := nativeRunnerPlan(t, original, migrate.Up)
	originalRelay.arm(plan.Cypher)
	if err := nativeRunnerFaultExecute(t, original, originalRelay, plan); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatal("committed original did not retain its lost-reply claim")
	}
	physicalID := nativeRunnerApp(t, f, index, label, []string{"lastName", "firstName"}, false, true)
	operatorRelay := nativeBoltRelayStart(t, f.boltURL, nativeBoltLoseCommitReply)
	operatorRelay.watch(plan.Cypher)
	operator := nativeRunnerOpen(t, f, operatorRelay.address(), fstest.MapFS{})
	claim, err := operator.InspectClaim(ctx)
	if err != nil || claim == nil || !claim.Ready || claim.CancellationWitness || claim.CancellationReady {
		t.Fatal("committed original was not independently success-ready")
	}
	before, witness := nativeRunnerControlHash(t, f), nativeRunnerWitness(t, f)
	if err := operator.CancelClaim(ctx, claim.Token); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("operator cancellation accepted an already committed original")
	}
	if nativeRunnerControlHash(t, f) != before || nativeRunnerWitness(t, f) != witness || nativeRunnerApp(t, f, index, label, []string{"lastName", "firstName"}, false, true) != physicalID {
		t.Fatal("refused cancellation changed committed application or journal state")
	}
	nativeCancelMarker(t, f, claim.CancellationToken, false)
	direct := nativeRunnerOpen(t, f, f.boltURL, fstest.MapFS{})
	if err := direct.Resume(ctx); err != nil {
		t.Fatal("direct source-free Resume could not complete the original successful migration")
	}
	status, err := original.Status(ctx)
	if err != nil || status.Dirty || status.Current != "1" || originalRelay.count() != 1 || operatorRelay.watched() != 0 {
		t.Fatal("original-success recovery was canceled or replayed")
	}
	nativeRunnerJournalEvents(t, f, 2)
}

func TestNativeNeo4jCancelClaimLostReplyResumesDirect(t *testing.T) {
	f := nativeRunnerSetup(t)
	files, index, _, label := nativeRunnerFiles(t, f)
	originalRelay := nativeBoltRelayStart(t, f.boltURL, nativeBoltHoldCommitRequest)
	original := nativeRunnerOpen(t, f, originalRelay.address(), files)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	if err := original.Initialize(ctx); err != nil {
		t.Fatal("initialize cancellation reply-loss fixture failed")
	}
	element := nativeCancelElement(t, f)
	plan := nativeRunnerPlan(t, original, migrate.Up)
	originalRelay.arm(plan.Cypher)
	if err := nativeRunnerFaultExecute(t, original, originalRelay, plan); !errors.Is(err, migrate.ErrDirty) {
		t.Fatal("original operation did not retain its claim")
	}
	nativeCancelReleaseOriginal(t, originalRelay)
	direct := nativeRunnerOpen(t, f, f.boltURL, fstest.MapFS{})
	claim, err := direct.InspectClaim(ctx)
	if err != nil || claim == nil || !claim.PredecessorExists || claim.Ready || claim.CancellationReady || claim.CancellationWitness {
		t.Fatal("original rollback has incompatible cancellation evidence")
	}
	state, _ := nativeCancelJournalRead(t, f, element)
	if claim.CancellationToken != nativeCancelExpectedToken(state.Identity, claim.Token) {
		t.Fatal("cancellation witness is not deterministic for this journal and claim")
	}
	cancellationRelay := nativeBoltRelayStart(t, f.boltURL, nativeBoltLoseCommitReply)
	cancellationRelay.watch(plan.Cypher)
	operator := nativeRunnerOpen(t, f, cancellationRelay.address(), fstest.MapFS{})
	cancellationRelay.arm(nativeCancelMarkerCypher(claim.CancellationToken))
	err = nativeCancelFaultCall(t, cancellationRelay, func(ctx context.Context) error { return operator.CancelClaim(ctx, claim.Token) })
	if !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatal("lost cancellation COMMIT reply lost dirty/unknown outcome")
	}
	if originalRelay.count() != 1 || cancellationRelay.count() != 1 || cancellationRelay.watched() != 0 {
		t.Fatal("cancellation replayed its marker or application Cypher")
	}
	markerID := nativeCancelMarker(t, f, claim.CancellationToken, true)
	nativeRunnerApp(t, f, index, label, nil, false, false)
	after, err := direct.InspectClaim(ctx)
	if err != nil || after == nil || after.Token != claim.Token || after.CancellationToken != claim.CancellationToken || !after.CancellationReady || !after.CancellationWitness || after.Ready || after.Witness || after.PredecessorExists {
		t.Fatal("fresh direct session could not prove committed cancellation")
	}
	if err := direct.Resume(ctx); err != nil {
		t.Fatal("direct source-free Resume could not finalize the committed cancellation")
	}
	nativeCancelAssertClean(t, f, original, element, claim.Token)
	if nativeCancelMarker(t, f, claim.CancellationToken, true) != markerID || originalRelay.count() != 1 || cancellationRelay.count() != 1 || cancellationRelay.watched() != 0 {
		t.Fatal("Resume replayed cancellation or application DDL")
	}
	if _, err := original.Execute(ctx, migrate.Up, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("recovered cancellation accepted the original stale approval")
	}
}
