// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"crypto/tls"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-gen-ecosystem/go-migrate/internal/redshifttarget"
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
		if _, _, err := Resolve(db); !errors.Is(err, ErrRedshiftConfig) || strings.Contains(err.Error(), "private-password") {
			t.Fatalf("Resolve routed a native profile through PostgreSQL: %v", err)
		}
		if conn, _, _, err := OpenWithEndpoint(t.Context(), db); conn != nil || !errors.Is(err, ErrRedshiftConfig) {
			t.Fatalf("Open attempted offline connection: %v", err)
		}
	}
	if inferDriver("redshift://private.invalid/dev") != RedshiftDriver || inferDriver("postgres://private.invalid/dev") != "postgres" {
		t.Fatal("Redshift/PostgreSQL URI inference conflated")
	}
}

func redshiftConfigURI() string {
	return "redshift://operator:explicit-secret@Warehouse.EXAMPLE/analytics?gomigrate_schema=app&gomigrate_namespace=11111111-1111-1111-1111-111111111111&gomigrate_generation=" + strings.Repeat("a", 64)
}

func TestRedshiftTargetParseIsOfflineAndMatchesTransport(t *testing.T) {
	noCockroachService(t)
	db := Database{DSN: redshiftConfigURI()}
	want := redshifttarget.Target{Namespace: "11111111-1111-1111-1111-111111111111", Database: "analytics", Schema: "app", RestoreGeneration: strings.Repeat("a", 64)}
	target, endpoint, err := ParseRedshiftTarget(db)
	if err != nil || target != want || endpoint != "warehouse.example:5439" {
		t.Fatal("offline parse changed expected target or credential-free route")
	}
	cfg, schema, err := redshiftProfile.config(db)
	if err != nil || schema != want.Schema || cfg.Database != want.Database || cfg.Port != 5439 || cfg.User != "operator" || cfg.Password != "explicit-secret" || len(cfg.Fallbacks) != 0 {
		t.Fatal("shared pgwire transport changed explicit target, credentials or route")
	}
	if cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != "Warehouse.EXAMPLE" || cfg.TLSConfig.MinVersion < tls.VersionTLS12 {
		t.Fatal("Redshift transport omitted verified TLS")
	}
	if len(cfg.RuntimeParams) != 1 || cfg.RuntimeParams["application_name"] != "gomigrate" {
		t.Fatal("private target selectors reached PostgreSQL startup parameters")
	}
	// Parsing for catalog review must not consult service files or open the
	// selected CA path. Only establishing a connection needs those facilities.
	t.Setenv("PGSERVICE", "not-a-real-service")
	t.Setenv("PGSERVICEFILE", filepath.Join(t.TempDir(), "absent-service-file"))
	db.DSN += "&sslrootcert=" + url.QueryEscape(filepath.Join(t.TempDir(), "absent-ca-file"))
	if got, route, err := ParseRedshiftTarget(db); err != nil || got != want || route != endpoint {
		t.Fatal("offline target validation performed ambient or certificate-file lookup")
	}
	if _, _, err := redshiftProfile.config(db); !errors.Is(err, ErrRedshiftConfig) {
		t.Fatal("transport accepted an ambient service target source")
	}
}

func TestRedshiftRequiresExplicitAuthenticatedVerifiedTarget(t *testing.T) {
	noCockroachService(t)
	t.Setenv("PGUSER", "ambient-user")
	t.Setenv("PGPASSWORD", "ambient-password")
	t.Setenv("PGPASSFILE", filepath.Join(t.TempDir(), "private-passfile"))
	for _, mutate := range []func(*url.URL){
		func(u *url.URL) { q := u.Query(); q.Del("gomigrate_schema"); u.RawQuery = q.Encode() },
		func(u *url.URL) { q := u.Query(); q.Del("gomigrate_namespace"); u.RawQuery = q.Encode() },
		func(u *url.URL) { q := u.Query(); q.Del("gomigrate_generation"); u.RawQuery = q.Encode() },
		func(u *url.URL) {
			q := u.Query()
			q.Add("gomigrate_generation", strings.Repeat("b", 64))
			u.RawQuery = q.Encode()
		},
		func(u *url.URL) {
			q := u.Query()
			q.Set("gomigrate_namespace", "00000000-0000-0000-0000-000000000000")
			u.RawQuery = q.Encode()
		},
		func(u *url.URL) {
			q := u.Query()
			q.Set("gomigrate_generation", strings.Repeat("A", 64))
			u.RawQuery = q.Encode()
		},
		func(u *url.URL) { q := u.Query(); q.Set("gomigrate_schema", "pg_catalog"); u.RawQuery = q.Encode() },
		func(u *url.URL) {
			q := u.Query()
			q.Set("sslmode", "disable")
			u.Host = "127.0.0.1:5439"
			u.RawQuery = q.Encode()
		},
		func(u *url.URL) { q := u.Query(); q.Set("sslmode", "require"); u.RawQuery = q.Encode() },
		func(u *url.URL) { q := u.Query(); q.Set("sslmode", "verify-ca"); u.RawQuery = q.Encode() },
		func(u *url.URL) { q := u.Query(); q.Set("passfile", "private-passfile"); u.RawQuery = q.Encode() },
		func(u *url.URL) { q := u.Query(); q.Set("host", "other.example"); u.RawQuery = q.Encode() },
		func(u *url.URL) { q := u.Query(); q.Set("options", "private-options"); u.RawQuery = q.Encode() },
		func(u *url.URL) { u.User = nil },
		func(u *url.URL) { u.User = url.User("operator") },
		func(u *url.URL) { u.Path = "/OtherDatabase" },
		func(u *url.URL) { u.Host = "warehouse.example,other.example" },
		func(u *url.URL) { u.Fragment = "private-fragment" },
	} {
		u, err := url.Parse(redshiftConfigURI())
		if err != nil {
			t.Fatal(err)
		}
		mutate(u)
		target, endpoint, err := ParseRedshiftTarget(Database{DSN: u.String()})
		if !errors.Is(err, ErrRedshiftConfig) || target != (redshifttarget.Target{}) || endpoint != "" || strings.Contains(err.Error(), "private-") || strings.Contains(err.Error(), "explicit-secret") || strings.Contains(err.Error(), "warehouse") {
			t.Fatalf("unsafe target accepted or diagnostics disclosed configuration: %v", err)
		}
	}
	for _, scheme := range []string{"redshift", "postgres", "postgresql"} {
		u, err := url.Parse(redshiftConfigURI())
		if err != nil {
			t.Fatal(err)
		}
		u.Scheme, u.User = scheme, nil
		cfg, _, err := redshiftProfile.config(Database{Driver: RedshiftDriver, DSN: u.String(), User: "yaml-user", Password: "yaml-secret"})
		if err != nil || cfg.User != "yaml-user" || cfg.Password != "yaml-secret" {
			t.Fatal("explicit YAML authentication or selected native PostgreSQL URI alias lost")
		}
	}
}

func TestRedshiftNativeProfilePrecedenceAndSelectors(t *testing.T) {
	for _, use := range []Use{ForConnection, ForLint} {
		for _, inFlag := range []bool{false, true} {
			db := Database{Driver: RedshiftDriver, DSN: redshiftConfigURI()}
			overrides := Overrides{}
			if inFlag {
				overrides.Cluster = "private-cluster"
			} else {
				db.Cluster = "private-cluster"
			}
			if err := db.resolve(overrides, true, env(nil), use); !errors.Is(err, ErrRedshiftConfig) || strings.Contains(err.Error(), "private-cluster") {
				t.Fatal("Redshift accepted an ignored execution selector")
			}
		}
	}
	db := Database{Driver: RedshiftDriver, User: "${UNUSED_USER}", Password: "${UNUSED_PASSWORD}", Name: "${UNUSED_DATABASE}"}
	uri := strings.Replace(redshiftConfigURI(), "redshift://", "postgresql://", 1)
	if err := db.resolve(Overrides{DSN: uri}, true, func(name string) (string, bool) {
		if strings.HasPrefix(name, "UNUSED_") {
			t.Fatal("superseded credentials expanded")
		}
		return "", false
	}, ForConnection); err != nil || db.Driver != RedshiftDriver || db.Name != "" || db.User != "" || db.Password != "" {
		t.Fatal("higher-priority PostgreSQL URI discarded native contract or retained superseded credentials")
	}
}

func TestOpenRedshiftCancellationIsRedacted(t *testing.T) {
	noCockroachService(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	db := Database{DSN: redshiftConfigURI(), ConnectTimeout: time.Second}
	pool, target, err := OpenRedshift(ctx, db)
	if pool != nil || target != (redshifttarget.Target{}) || !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "explicit-secret") || strings.Contains(err.Error(), "Warehouse") {
		t.Fatalf("cancellation identity or error redaction lost: %v", err)
	}
	if pool, target, err := OpenRedshift(nil, db); pool != nil || target != (redshifttarget.Target{}) || !errors.Is(err, ErrRedshiftConfig) { //nolint:staticcheck // Exercise the public nil-context guard.
		t.Fatal("nil-context native open accepted")
	}
}
