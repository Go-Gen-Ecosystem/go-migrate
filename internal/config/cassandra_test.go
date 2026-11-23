// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestCassandraOfflineProfileDoesNotResolveConnectionFields(t *testing.T) {
	for _, driver := range []string{CassandraDriver, ""} {
		db := Database{Driver: driver, DSN: "cassandra://${UNUSED_USER}:${UNUSED_PASSWORD}@not-a-server.invalid/keyspace", Name: "${UNUSED_KEYSPACE}", Password: "${UNUSED_PASSWORD}"}
		err := db.resolve(Overrides{}, true, func(key string) (string, bool) {
			if strings.HasPrefix(key, "UNUSED_") {
				t.Fatalf("offline profile expanded connection field %s", key)
			}
			return "", false
		}, ForLint)
		if err != nil || !reflect.DeepEqual(db, Database{Driver: CassandraDriver}) {
			t.Fatalf("offline profile=%+v error=%v", db, err)
		}
	}
}

func TestCassandraDriverHintsAndExplicitSQLPrecedence(t *testing.T) {
	if inferDriver("CASSANDRA://db/keyspace") != CassandraDriver || inferDriver("schema.cql") != "" || inferDriver("cql://db/keyspace") != "" {
		t.Fatal("Cassandra driver inference widened beyond its explicit URI scheme")
	}
	lookup := func(string) (string, bool) { return "", false }
	db := Database{Driver: CassandraDriver, DSN: "cassandra://user:private-password@db/keyspace"}
	if err := db.resolve(Overrides{Driver: "sqlite"}, true, lookup, ForLint); err != nil || db.Driver != "sqlite" {
		t.Fatalf("explicit SQL driver overridden: %+v %v", db, err)
	}
	db = Database{DSN: "cassandra://${UNUSED_USER}:${UNUSED_PASSWORD}@db/keyspace"}
	if err := db.resolve(Overrides{}, true, func(key string) (string, bool) {
		if strings.HasPrefix(key, "UNUSED_") {
			t.Fatal("create resolved database credentials")
		}
		return "", false
	}, ForCreate); err != nil || db.Driver != CassandraDriver {
		t.Fatalf("create lost native format hint: %+v %v", db, err)
	}
}

func TestCassandraRejectsUnusedClusterSelectors(t *testing.T) {
	for _, use := range []Use{ForLint, ForConnection} {
		for _, flag := range []bool{false, true} {
			db := Database{Driver: CassandraDriver, DSN: "cassandra://127.0.0.1/keyspace"}
			o := Overrides{}
			if flag {
				o.Cluster = "private-selector"
			} else {
				db.Cluster = "private-selector"
			}
			err := db.resolve(o, true, func(string) (string, bool) { return "", false }, use)
			if err == nil || strings.Contains(err.Error(), "private-selector") {
				t.Fatalf("unused Cassandra cluster accepted/leaked: %v", err)
			}
		}
	}
}

func TestCassandraOfflineRetainsExplicitUnsupportedBaseline(t *testing.T) {
	for _, driver := range []string{CassandraDriver, "sqlite"} {
		cfg := Default()
		cfg.Database.Driver = driver
		err := cfg.resolve(Overrides{BaselineOnMigrate: "1"}, true, func(string) (string, bool) { return "", false }, ForLint)
		if err != nil || (cfg.Migrations.BaselineOnMigrate != "") != (driver == CassandraDriver) {
			t.Fatalf("unsupported CQL selector lost or SQL lint semantics changed: driver=%s baseline=%s error=%v", driver, cfg.Migrations.BaselineOnMigrate, err)
		}
	}
}
