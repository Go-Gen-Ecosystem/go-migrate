// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"strings"
	"testing"
)

func TestClickHouseLintResolvesSelectorsWithoutURICredentials(t *testing.T) {
	lookup := func(k string) (string, bool) {
		switch k {
		case "PASSWORD", "HOST", "PORT":
			t.Fatalf("offline lint attempted to resolve %s", k)
		case EnvClickHouseCluster:
			return "env_cluster", true
		}
		return "", false
	}
	for _, tc := range []struct{ uri, name, flag, wantDB, wantCluster string }{
		{"clickhouse://u:${PASSWORD}@${HOST}:${PORT}/sales", "", "", "sales", "env_cluster"},
		{"clickhouse://u:${PASSWORD}@localhost?database=sales", "sales", "cli_cluster", "sales", "cli_cluster"},
		{"clickhouse://u:${PASSWORD}@localhost/${UNKNOWN_DB}", "", "", "", "env_cluster"},
		{"${PRIVATE_DSN}", "known", "", "known", "env_cluster"},
	} {
		db := Database{Driver: ClickHouseDriver, DSN: tc.uri, Name: tc.name, Cluster: "${UNSET_YAML_CLUSTER}"}
		if err := db.resolve(Overrides{Cluster: tc.flag}, true, lookup, ForLint); err != nil {
			t.Fatal(err)
		}
		if db.DSN != "" || db.Name != tc.wantDB || db.Cluster != tc.wantCluster {
			t.Fatalf("wrong offline target: %q/%q", db.Name, db.Cluster)
		}
	}
}

func TestClickHouseDatabaseRejectsConflictingTargetsWithoutEchoingURI(t *testing.T) {
	for _, tc := range []struct{ uri, name string }{
		{"clickhouse://user:private@node/db?database=other", ""},
		{"clickhouse://user:private@node/db", "other"},
		{"clickhouse://user:private@node/db?database=db&database=db", ""},
		{"clickhouse://user:private@node/db?database=", ""},
		{"clickhouse://user:private@node/db#fragment", ""},
	} {
		if _, err := ClickHouseDatabase(tc.uri, tc.name); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatalf("incorrect target handling: %v", err)
		}
	}
	for _, tc := range []struct{ uri, name string }{
		{"clickhouse://node/sales", ""}, {"clickhouse://node?database=sales", ""}, {"clickhouse://node", "sales"},
		{"clickhouse://node1:9000,node2:9000/sales?database=sales", "sales"},
	} {
		if name, err := ClickHouseDatabase(tc.uri, tc.name); err != nil || name != "sales" {
			t.Fatalf("database=%q err=%v", name, err)
		}
	}
}

func TestOverridingClickHouseDSNDiscardsItsCluster(t *testing.T) {
	for _, use := range []Use{ForConnection, ForDatabase, ForLint} {
		db := Database{Driver: ClickHouseDriver, DSN: "clickhouse://node/sales", Cluster: "${UNSET_CLUSTER}"}
		if err := db.resolve(Overrides{DSN: "postgres://node/sales"}, true, env(nil), use); err != nil || db.Driver != "postgres" || db.Cluster != "" {
			t.Fatalf("stale ClickHouse settings affected PostgreSQL: driver=%q cluster=%q err=%v", db.Driver, db.Cluster, err)
		}
	}
}

func TestClickHouseCloudProfileSurvivesSameSchemeDSNOverrides(t *testing.T) {
	for _, use := range []Use{ForConnection, ForDatabase, ForLint} {
		for _, profile := range []string{ClickHouseCloudDriver, "${DEPLOY_PROFILE}"} {
			db := Database{Driver: profile, DSN: "${UNSET_PASSWORD}"}
			overrides := Overrides{DSN: "clickhouse://test/warehouse"}
			if err := db.resolve(overrides, true, env(map[string]string{"DEPLOY_PROFILE": ClickHouseCloudDriver}), use); err != nil {
				t.Fatal(err)
			}
			if db.Driver != ClickHouseCloudDriver || (use == ForLint && (db.Name != "warehouse" || db.DSN != "")) {
				t.Fatalf("Cloud profile lost: use=%v driver=%q db=%q", use, db.Driver, db.Name)
			}
		}
	}
	db := Database{Driver: ClickHouseCloudDriver}
	if err := db.resolve(Overrides{DSN: "postgres://test/warehouse"}, true, env(nil), ForDatabase); err != nil || db.Driver != "postgres" {
		t.Fatalf("different engine override: %q, %v", db.Driver, err)
	}
}

func TestClickHouseCloudLintRejectsClusterAndAvoidsCredentials(t *testing.T) {
	lookup := func(key string) (string, bool) {
		if key == "PASSWORD" || key == "HOST" {
			t.Fatalf("offline Cloud lint read %s", key)
		}
		return "", false
	}
	for _, tc := range []struct{ configured, flag string }{{}, {configured: "prod"}, {flag: "prod"}} {
		db := Database{Driver: ClickHouseCloudDriver, DSN: "clickhouse://u:${PASSWORD}@${HOST}/warehouse", Cluster: tc.configured}
		err := db.resolve(Overrides{Cluster: tc.flag}, true, lookup, ForLint)
		if tc.configured != "" || tc.flag != "" {
			if err == nil {
				t.Fatal("Cloud catalog silently accepted a cluster selector")
			}
			continue
		}
		if err != nil || db.Name != "warehouse" || db.DSN != "" {
			t.Fatalf("offline Cloud selection: %q, %v", db.Name, err)
		}
	}
}
