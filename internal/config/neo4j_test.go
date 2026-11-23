// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"strings"
	"testing"
)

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

func TestOpenNeo4jSeparatesCredentialsDatabaseAndRoute(t *testing.T) {
	for _, tc := range []struct{ dsn, name, database, target string }{
		{"bolt://operator:p%40ss@db:17687/inventory", "", "inventory", "bolt://db:17687"},
		{"neo4j+s://db/?region=west", "inventory", "inventory", "neo4j+s://db:7687?region=west"},
		{"bolt+unix:///var/run/db.sock", "inventory", "inventory", "bolt+unix:///var/run/db.sock"},
	} {
		db := Database{Driver: Neo4jDriver, DSN: tc.dsn, Name: tc.name}
		driver, database, err := OpenNeo4j(db)
		if err != nil {
			t.Fatal(err)
		}
		target := driver.Target()
		if database != tc.database || target.User != nil || target.String() != tc.target || inferDriver(tc.dsn) != Neo4jDriver {
			t.Error("driver did not preserve the credential-free route and explicit database")
		}
		if err := driver.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOpenNeo4jRejectsAmbiguousAndMalformedTargetsWithoutLeakingCredentials(t *testing.T) {
	const private = "fixture-password"
	for _, dsn := range []string{
		"bolt://u:" + private + "@host", "bolt://u:" + private + "@host/system", "bolt://host/db%2Fother",
		"bolt://host:0/db", "bolt://host:/db", "bolt://host:65536/db", "bolt://host/db#" + private,
		"https://host/db", "bolt+unix://host/db", "neo4j://host/db?a=1&a=" + private, "bolt://host/db?x=" + private,
		"bolt://u:" + private + "%zz@host/db", "bolt://:" + private + "@host/db",
	} {
		d, _, err := OpenNeo4j(Database{Driver: Neo4jDriver, DSN: dsn})
		if err == nil || d != nil || strings.Contains(err.Error(), private) {
			t.Fatal("malformed URI was accepted or its credentials were exposed")
		}
	}
	for _, db := range []Database{
		{Driver: Neo4jDriver, DSN: "bolt://db/one", Name: "two"},
		{Driver: Neo4jDriver, DSN: "bolt://db/one", Password: private},
		{Driver: Neo4jDriver, DSN: "bolt://db/one", MaxOpenConns: -1},
	} {
		if d, _, err := OpenNeo4j(db); err == nil || d != nil || strings.Contains(err.Error(), private) {
			t.Fatal("ambiguous or invalid database configuration was accepted or exposed")
		}
	}
}

func TestNeo4jURIOverridesIgnoreUnusedYAMLCredentials(t *testing.T) {
	db := Database{Driver: Neo4jDriver, DSN: "bolt://old", Name: "${OLD_DB}", User: "${OLD_USER}", Password: "${OLD_PASSWORD}"}
	lookup := func(key string) (string, bool) {
		if strings.HasPrefix(key, "OLD_") {
			t.Fatalf("looked up superseded YAML field %s", key)
		}
		return "", false
	}
	if err := db.resolve(Overrides{DSN: "bolt://operator:fixture@db/new"}, true, lookup, ForDatabase); err != nil {
		t.Fatal(err)
	}
	driver, database, err := OpenNeo4j(db)
	if err != nil || database != "new" {
		t.Fatal("higher-priority URI did not select the database")
	}
	if err := driver.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestNeo4jRejectsUnusedYAMLClusterForExecution(t *testing.T) {
	db := Database{Driver: Neo4jDriver, DSN: "bolt://db/warehouse", Cluster: "analytics"}
	err := db.resolve(Overrides{}, true, func(string) (string, bool) { return "", false }, ForConnection)
	if err == nil {
		t.Fatal("configured cluster selector was silently discarded before execution")
	}
}
