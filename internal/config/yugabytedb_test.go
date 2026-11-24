// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"errors"
	"strings"
	"testing"
)

func TestYugabyteDSNProfileAndOverrides(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	t.Setenv("PGSERVICEFILE", "")
	unused := func(key string) (string, bool) {
		if strings.HasPrefix(key, "UNUSED_") {
			t.Fatalf("expanded superseded credential %q", key)
		}
		return "", false
	}
	for _, use := range []Use{ForCreate, ForLint} {
		db := Database{DSN: "yugabytedb://${UNUSED_USER}@host/app?gomigrate_schema=billing"}
		if err := db.resolve(Overrides{}, true, unused, use); err != nil || db.Driver != YugabyteDBDriver || db.DSN != "" {
			t.Fatalf("offline profile driver=%q error=%v", db.Driver, err)
		}
	}
	db := Database{Driver: " YugabyteDB ", Name: "${UNUSED_NAME}", User: "${UNUSED_USER}", Password: "${UNUSED_PASSWORD}"}
	err := db.resolve(Overrides{DSN: "postgresql://migrator@ysql.example/inventory?gomigrate_schema=Billing"}, true, unused, ForConnection)
	if err != nil || db.Driver != YugabyteDBDriver || db.Name != "" || db.User != "" || db.Password != "" {
		t.Fatalf("native PostgreSQL-wire profile lost on override: %v", err)
	}
	cfg, schema, err := yugabyteProfile.config(db)
	if err != nil || cfg.Port != 5433 || cfg.Database != "inventory" || cfg.User != "migrator" || schema != "Billing" || cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != "ysql.example" || len(cfg.Fallbacks) != 0 {
		t.Fatalf("wrong default YSQL target or TLS: %v", err)
	}
	db = Database{DSN: "yugabytedb://m@127.0.0.1:15433/app?gomigrate_schema=public&sslmode=disable"}
	cfg, schema, err = yugabyteProfile.config(db)
	if err != nil || cfg.Port != 15433 || cfg.TLSConfig != nil || schema != "public" {
		t.Fatalf("explicit local YSQL target: %v", err)
	}
	for _, use := range []Use{ForConnection, ForLint} {
		selected := db
		if err := selected.resolve(Overrides{Cluster: "unused"}, true, unused, use); !errors.Is(err, ErrYugabyteDBConfig) {
			t.Fatalf("cluster selector accepted: %v", err)
		}
	}
}

func TestYugabyteRejectsUnsafeRouteAndGenericOpen(t *testing.T) {
	const secret = "fixture-secret"
	for _, uri := range []string{
		"cockroachdb://m:" + secret + "@server/inventory?gomigrate_schema=public",
		"yugabytedb://m:" + secret + "@127.0.0.1/app?gomigrate_schema=public&sslmode=disable",
		"yugabytedb://server/app?gomigrate_schema=public&sslmode=disable",
		"yugabytedb://server/app?gomigrate_schema=public&sslmode=prefer",
		"yugabytedb://server/app?gomigrate_schema=public&options=" + secret,
		"yugabytedb://server/app?gomigrate_schema=Yb_private",
		"yugabytedb://server/app?gomigrate_schema=pG_catalog",
		"yugabytedb://server/app?gomigrate_schema=GoMigrate_x",
		"yugabytedb://server/app?gomigrate_schema=INFORMATION_SCHEMA",
	} {
		pool, schema, err := OpenYugabyteDB(t.Context(), Database{Driver: YugabyteDBDriver, DSN: uri})
		if !errors.Is(err, ErrYugabyteDBConfig) || strings.Contains(err.Error(), secret) || pool != nil || schema != "" {
			t.Fatalf("unsafe native URI reached driver or leaked a credential: %v", err)
		}
	}
	for _, db := range []Database{
		{Driver: YugabyteDBDriver, DSN: "postgres://m:" + secret + "@server/app"},
		{Driver: "postgres", DSN: "yugabytedb://m:" + secret + "@server/app"},
	} {
		pool, _, err := Open(t.Context(), db)
		if !errors.Is(err, ErrYugabyteDBConfig) || strings.Contains(err.Error(), secret) || pool != nil {
			t.Fatalf("generic opener accepted a native target: %v", err)
		}
	}
}
