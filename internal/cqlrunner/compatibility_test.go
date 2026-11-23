// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cqlrunner

import (
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// These values use the pre-extraction Cassandra v1 framing at committed
// 1d91fa92d21e7e15421fd4970257d7ea7eed9403. Changing shared internals must not
// invalidate approvals or rewrite an existing Apache journal payload.
func TestCassandraV1ApprovalAndControlEncodingRemainByteCompatible(t *testing.T) {
	files := catalogFixture("CREATE TABLE events(id uuid PRIMARY KEY)")
	files["001_events.down.cql"] = &fstest.MapFile{Data: []byte("DROP TABLE events")}
	r := testRunner(t, files)
	state := journalState{Identity: strings.Repeat("a", 32), Revision: 4}
	target := Target{Identity: strings.Repeat("b", 64)}
	choice, err := selectMigration(r.catalog, state, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.review(migrate.Up, target, state, choice, Evidence{})
	if err != nil {
		t.Fatal(err)
	}
	if r.catalogID != "58ae93ef3075754b639c37bf2701e2d06c24e17e376f82b61da1a0f41c896356" || p.newID != "481cbf33-1e77-8384-83f2-214aa5db1bc8" || p.plan.ID != "aef7e4759f7ca096a5a2be686ec0617d28090aa06113b79de6978207137ec094" {
		t.Fatalf("Cassandra v1 approval changed: catalog=%s table=%s plan=%s", r.catalogID, p.newID, p.plan.ID)
	}
	genesis := journalState{Format: 1, Keyspace: "Inventory", ControlID: "24b91a72-f661-4171-90f6-d77d3c680681", Identity: strings.Repeat("a", 32), Scope: strings.Repeat("b", 64)}
	row, err := encodeJournal(genesis)
	if err != nil {
		t.Fatal(err)
	}
	const expected = `{"Format":1,"Keyspace":"Inventory","ControlID":"24b91a72-f661-4171-90f6-d77d3c680681","Identity":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Scope":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","Revision":0,"Applied":null,"Tables":null,"Claim":null}`
	if row.Payload != expected {
		t.Fatalf("Cassandra v1 payload changed: %s", row.Payload)
	}
	if _, err := decodeJournal(journalRow{Identity: genesis.Identity, Payload: expected}); err != nil {
		t.Fatal(err)
	}
}
