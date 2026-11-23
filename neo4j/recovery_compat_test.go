// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

func TestCancelClaimFromLegacyJournal(t *testing.T) {
	runner, db := runnerFixture(t)
	identity, predecessor, token := strings.Repeat("e", 32), strings.Repeat("c", 32), strings.Repeat("f", 32)
	// The 75cbf01 writer allowed every 32-hex value, including those starting
	// with c. Supply its persisted bytes directly, independently of the current
	// writer. This claim was durable before the application transaction began.
	db.payload = `{"Format":1,"Identity":"` + identity + `","Target":"` + db.target + `","Witness":"` + predecessor + `","Events":[` +
		`{"Kind":"claim","Token":"` + token + `","Predecessor":"` + predecessor + `","Direction":"up","Version":"0",` +
		`"Checksum":"d0a378b32b34081b599cc2c8027af8f969563a4af82c0fc508974963dadd1645",` +
		`"Before":"2b8e656324e487b6a9447ec2ee8982870435dfc8cd8fad3fef61e7d6e30a869c","Target":"` + db.target + `",` +
		`"Statement":{"Kind":"create_range_index","Name":"people","Label":"Person","Properties":["last","first"],` +
		"\"Cypher\":\"CREATE RANGE INDEX `people` FOR (n:`Person`) ON (n.`last`, n.`first`)\"}}]}"
	db.indexes[controlConstraint] = []*bolt.Record{indexRecord(controlConstraint, witnessLabel, []string{"key"}, controlConstraint)}
	db.constraints[controlConstraint] = []*bolt.Record{constraintRecord(controlConstraint, witnessLabel, []string{"key"})}
	genesis := genesisName(identity)
	db.indexes[genesis] = []*bolt.Record{indexRecord(genesis, witnessLabel, []string{"g_" + identity}, nil)}
	old := witnessPrefix + predecessor
	db.indexes[old] = []*bolt.Record{indexRecord(old, witnessLabel, []string{"w_" + predecessor}, nil)}

	claim, err := runner.InspectClaim(t.Context())
	if err != nil || claim == nil || claim.Token != token || !claim.PredecessorExists || claim.Ready {
		t.Fatalf("cannot inspect unresolved v1 claim: %+v, %v", claim, err)
	}
	if err := runner.CancelClaim(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	status, err := runner.Status(t.Context())
	if err != nil || status.Dirty || status.Current != "" || status.Pending != 2 || len(db.statements) != 0 {
		t.Fatalf("cancellation changed application progress: %+v, %v", status, err)
	}
	plan, err := runner.Plan(t.Context(), migrate.Up)
	if err != nil || plan.Version != "0" {
		t.Fatalf("fresh plan lost the canceled v1 migration: %+v, %v", plan, err)
	}
	if _, err := runner.Execute(t.Context(), migrate.Up, plan.ID); err != nil || len(db.statements) != 1 {
		t.Fatalf("fresh approval failed after v1 recovery: statements=%d, %v", len(db.statements), err)
	}
}
