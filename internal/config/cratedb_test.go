// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestCrateDBProfileAndOfflineResolution(t *testing.T) {
	noCockroachService(t)
	unused := func(key string) (string, bool) {
		if strings.HasPrefix(key, "UNUSED_") {
			t.Fatalf("expanded unused connection setting %q", key)
		}
		return "", false
	}
	for _, use := range []Use{ForCreate, ForLint} {
		db := Database{DSN: "cratedb://${UNUSED_USER}:${UNUSED_PASSWORD}@private.invalid/doc?gomigrate_schema=App", Name: "${UNUSED_NAME}"}
		if err := db.resolve(Overrides{}, true, unused, use); err != nil || !reflect.DeepEqual(db, Database{Driver: CrateDBDriver}) {
			t.Fatalf("offline profile=%+v error=%v", db, err)
		}
	}
	for _, uri := range []string{
		"cratedb://migrator@crate.example/doc?gomigrate_schema=App&sslmode=verify-full",
		"postgresql://migrator@crate.example/doc?gomigrate_schema=App&sslmode=verify-full",
	} {
		db := Database{Driver: " CrateDB ", Name: "${UNUSED_NAME}", User: "${UNUSED_USER}", Password: "${UNUSED_PASSWORD}"}
		if err := db.resolve(Overrides{DSN: uri}, true, unused, ForConnection); err != nil || db.Driver != CrateDBDriver || db.Name != "" || db.User != "" || db.Password != "" {
			t.Fatalf("native URI resolution=%+v error=%v", db, err)
		}
		cfg, schema, err := crateProfile.config(db)
		if err != nil || cfg.Host != "crate.example" || cfg.Port != 5432 || cfg.Database != "doc" || cfg.User != "migrator" || schema != "App" || cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != "crate.example" || len(cfg.Fallbacks) != 0 || !reflect.DeepEqual(cfg.RuntimeParams, map[string]string{"application_name": "gomigrate"}) {
			t.Fatalf("native route or verified TLS changed: %v", err)
		}
	}
	for _, host := range []string{"127.0.0.1", "[::1]"} {
		cfg, schema, err := crateProfile.config(Database{DSN: "cratedb://crate@" + host + ":15432/doc?gomigrate_schema=App&sslmode=disable"})
		if err != nil || cfg.Port != 15432 || cfg.TLSConfig != nil || schema != "App" || len(cfg.Fallbacks) != 0 {
			t.Fatalf("explicit numeric loopback route: %v", err)
		}
	}
	for _, use := range []Use{ForConnection, ForLint} {
		db := Database{Driver: CrateDBDriver, DSN: "cratedb://crate.example/doc?gomigrate_schema=App"}
		if err := db.resolve(Overrides{Cluster: "private-cluster"}, true, unused, use); !errors.Is(err, ErrCrateDBConfig) || strings.Contains(err.Error(), "private-") {
			t.Fatalf("ignored cluster selector accepted/leaked: %v", err)
		}
	}
	if OfflineSQLName(CrateDBDriver) != "" || OfflineSQLName(RedshiftDriver) != "Redshift" {
		t.Fatal("CrateDB still uses the offline-only connection gate")
	}
}

func TestCrateDBRejectsUnsafeRoutesAndGenericOpen(t *testing.T) {
	noCockroachService(t)
	const secret = "private-credential"
	for _, uri := range []string{
		"cratedb://m:" + secret + "@127.0.0.1/doc?gomigrate_schema=App&sslmode=disable",
		"cratedb://localhost/doc?gomigrate_schema=App&sslmode=disable",
		"cratedb://crate.example/doc?gomigrate_schema=App&sslmode=prefer",
		"cratedb://crate.example/doc?gomigrate_schema=App&options=" + secret,
		"cratedb://crate.example/doc?gomigrate_schema=App&host=" + secret,
		"cratedb://crate.example,other.example/doc?gomigrate_schema=App",
		"cratedb://crate.example/doc?gomigrate_schema=App&gomigrate_schema=Other",
		"cratedb://crate.example/?gomigrate_schema=App",
		"cratedb://crate.example/doc",
		"yugabytedb://m:" + secret + "@crate.example/doc?gomigrate_schema=App",
	} {
		pool, schema, err := OpenCrateDB(t.Context(), Database{Driver: CrateDBDriver, DSN: uri})
		if pool != nil || schema != "" || !errors.Is(err, ErrCrateDBConfig) || strings.Contains(err.Error(), secret) {
			t.Fatalf("unsafe route reached driver/leaked: %v", err)
		}
	}
	for _, schema := range []string{"sys", "SYS", "blob", "BlOb", "information_schema", "INFORMATION_SCHEMA", "pg_catalog", "pG_Temp", "gomigrate_control", "GoMigrate_Control", "_internal", "App.other", strings.Repeat("x", 64)} {
		if _, _, err := crateProfile.config(Database{Driver: CrateDBDriver, DSN: "cratedb://crate.example/doc?gomigrate_schema=" + schema}); !errors.Is(err, ErrCrateDBConfig) {
			t.Fatalf("protected schema accepted: %q error=%v", schema, err)
		}
	}
	for _, db := range []Database{
		{Driver: CrateDBDriver, DSN: "postgres://m:" + secret + "@crate.example/doc"},
		{Driver: "postgres", DSN: "cratedb://m:" + secret + "@crate.example/doc"},
		{DSN: "cratedb://crate.example/doc?gomigrate_schema=App"},
	} {
		pool, _, err := Open(t.Context(), db)
		if pool != nil || !errors.Is(err, ErrCrateDBConfig) || strings.Contains(err.Error(), secret) {
			t.Fatalf("generic PostgreSQL opener accepted native target: %v", err)
		}
	}
	for _, driver := range []string{"postgres", "pgx"} {
		if name, _, err := Resolve(Database{Driver: driver, DSN: "postgres://fixture@db.example/app?sslmode=verify-full"}); err != nil || name != "postgres" {
			t.Fatalf("ordinary PostgreSQL profile changed: driver=%s error=%v", driver, err)
		}
	}
}

func TestOpenCrateDBPreservesCancellationWithoutConnectionDetails(t *testing.T) {
	noCockroachService(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	pool, schema, err := OpenCrateDB(ctx, Database{DSN: "cratedb://crate@127.0.0.1:15432/doc?gomigrate_schema=App&sslmode=disable"})
	if pool != nil || schema != "" || !errors.Is(err, context.Canceled) || errors.Is(err, ErrCrateDBConfig) || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("runtime cancellation misclassified/leaked: %v", err)
	}
	if pool, schema, err := OpenCrateDB(nil, Database{}); pool != nil || schema != "" || !errors.Is(err, ErrCrateDBConfig) { //nolint:staticcheck // Exercise the public nil-context guard.
		t.Fatalf("nil context accepted: %v", err)
	}
}
