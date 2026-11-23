// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedshiftOfflineConfigurationNeverExpandsCredentials(t *testing.T) {
	for _, driver := range []string{"", "redshift"} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		body := "database:\n  driver: " + driver + "\n  dsn: redshift://${REDSHIFT_UNSET_USER}:${REDSHIFT_UNSET_PASSWORD}@private.invalid/dev\n  password: ${REDSHIFT_UNSET_PASSWORD}\n"
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		lookup := func(name string) (string, bool) {
			if strings.HasPrefix(name, "REDSHIFT_UNSET_") {
				t.Fatal("offline config resolved a connection credential")
			}
			return "", false
		}
		cfg, err := Load(path, true, Overrides{}, lookup, ForLint)
		if err != nil || cfg.Database.Driver != RedshiftDriver || cfg.Database.DSN != "" || cfg.Database.Password != "" {
			t.Fatalf("offline config: %+v %v", cfg.Database, err)
		}
		for _, use := range []Use{ForConnection, ForDatabase} {
			if _, err := Load(path, true, Overrides{}, lookup, use); !errors.Is(err, ErrRedshiftOffline) || strings.Contains(err.Error(), "private.invalid") {
				t.Fatalf("online config was not refused before expansion: %v", err)
			}
		}
		cfg, err = Load(path, true, Overrides{}, lookup, ForCreate)
		if err != nil || cfg.Database.Driver != RedshiftDriver {
			t.Fatalf("offline SQL authoring config: %+v %v", cfg.Database, err)
		}
	}
	if cfg, err := Load(filepath.Join(t.TempDir(), "missing"), false, Overrides{Driver: RedshiftDriver}, env(nil), ForLint); err != nil || cfg.Database.Driver != RedshiftDriver {
		t.Fatalf("no-DSN lint config: %+v %v", cfg, err)
	}
}

func TestRedshiftConnectionNeverFallsBackToPostgres(t *testing.T) {
	for _, db := range []Database{
		{Driver: RedshiftDriver},
		{Driver: " ReDsHiFt ", DSN: "postgres://private-password@127.0.0.1:1/dev"},
		{DSN: "REDSHIFT://private-password@127.0.0.1:1/dev"},
		{Driver: "postgres", DSN: "redshift://private-password@127.0.0.1:1/dev"},
	} {
		if _, _, err := Resolve(db); !errors.Is(err, ErrRedshiftOffline) || strings.Contains(err.Error(), "private-password") {
			t.Fatalf("Resolve routed an offline profile: %v", err)
		}
		if conn, _, _, err := OpenWithEndpoint(t.Context(), db); conn != nil || !errors.Is(err, ErrRedshiftOffline) {
			t.Fatalf("Open attempted offline connection: %v", err)
		}
	}
	if inferDriver("redshift://private.invalid/dev") != RedshiftDriver || inferDriver("postgres://private.invalid/dev") != "postgres" {
		t.Fatal("Redshift/PostgreSQL URI inference conflated")
	}
}
