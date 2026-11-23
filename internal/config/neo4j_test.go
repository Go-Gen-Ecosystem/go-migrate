// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import "testing"

func TestNeo4jURISelectsNativeCatalogWithoutCredentials(t *testing.T) {
	for _, scheme := range []string{"neo4j", "neo4j+s", "neo4j+ssc", "bolt", "bolt+s", "bolt+ssc"} {
		t.Run(scheme, func(t *testing.T) {
			db := Database{DSN: scheme + "://user:${UNUSED_NEO4J_PASSWORD}@localhost"}
			if err := db.resolve(Overrides{}, true, func(key string) (string, bool) {
				if key == "UNUSED_NEO4J_PASSWORD" {
					t.Fatal("offline validation attempted to load a password")
				}
				return "", false
			}, ForLint); err != nil || db.Driver != Neo4jDriver || db.DSN != "" {
				t.Fatalf("offline URI resolution: driver=%q, err=%v", db.Driver, err)
			}
		})
	}
	for _, invalid := range []string{"neo4j:local", "bolt+unknown://node", "neo4jproxy://node"} {
		if driver := inferDriver(invalid); driver != "" {
			t.Fatalf("unexpected driver %q for %q", driver, invalid)
		}
	}
}
