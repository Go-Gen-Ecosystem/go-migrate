// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
)

func noCockroachService(t *testing.T) {
	t.Helper()
	t.Setenv("PGSERVICE", "")
	t.Setenv("PGSERVICEFILE", "")
}

func TestCockroachConfigKeepsOfflineCredentialsIndependent(t *testing.T) {
	for _, use := range []Use{ForLint, ForCreate} {
		for _, driver := range []string{"", CockroachDBDriver} {
			db := Database{Driver: driver, DSN: "cockroachdb://${UNUSED_USER}:${UNUSED_PASSWORD}@not-a-server.invalid/app?gomigrate_schema=public", Name: "${UNUSED_NAME}", Password: "${UNUSED_PASSWORD}"}
			err := db.resolve(Overrides{}, true, func(key string) (string, bool) {
				if strings.HasPrefix(key, "UNUSED_") {
					t.Fatalf("offline credential lookup: %s", key)
				}
				return "", false
			}, use)
			if err != nil || !reflect.DeepEqual(db, Database{Driver: CockroachDBDriver}) {
				t.Fatalf("offline profile=%+v error=%v", db, err)
			}
		}
	}
	if inferDriver("COCKROACHDB://host/app") != CockroachDBDriver || inferDriver("postgresql://host/app") != "postgres" {
		t.Fatal("native and PostgreSQL inference conflated")
	}
	if Default().Database.Driver != "" {
		t.Fatal("native profile changed defaults")
	}
}

func TestCockroachProfileSurvivesHigherPriorityPostgresURI(t *testing.T) {
	for _, flag := range []bool{false, true} {
		db := Database{Driver: CockroachDBDriver, Name: "${UNUSED_NAME}", User: "${UNUSED_USER}", Password: "${UNUSED_PASSWORD}"}
		uri := "postgresql://fixture:literal%24password@db.example/app?gomigrate_schema=public"
		o := Overrides{}
		if flag {
			o.DSN = uri
		}
		err := db.resolve(o, true, func(key string) (string, bool) {
			if !flag && key == EnvDSN {
				return uri, true
			}
			if strings.HasPrefix(key, "UNUSED_") {
				t.Fatalf("superseded YAML expanded: %s", key)
			}
			return "", false
		}, ForConnection)
		if err != nil || db.Driver != CockroachDBDriver || db.Name != "" || db.User != "" || db.Password != "" {
			t.Fatalf("native precedence=%+v error=%v", db, err)
		}
	}
	db := Database{Driver: "postgres", DSN: "postgresql://db.example/app"}
	if err := db.resolve(Overrides{}, true, func(string) (string, bool) { return "", false }, ForConnection); err != nil || db.Driver != "postgres" {
		t.Fatalf("PostgreSQL profile changed: %v", err)
	}
}

func TestCockroachRejectsIgnoredSelectorsAndGenericExecutor(t *testing.T) {
	for _, use := range []Use{ForLint, ForConnection} {
		for _, flag := range []bool{false, true} {
			db := Database{Driver: CockroachDBDriver, DSN: "cockroachdb://127.0.0.1/app?gomigrate_schema=public"}
			o := Overrides{}
			if flag {
				o.Cluster = "private-cluster"
			} else {
				db.Cluster = "private-cluster"
			}
			if err := db.resolve(o, true, func(string) (string, bool) { return "", false }, use); !errors.Is(err, ErrCockroachDBConfig) || strings.Contains(err.Error(), "private-cluster") {
				t.Fatalf("cluster selector accepted/leaked: %v", err)
			}
		}
	}
	cfg := Default()
	cfg.Database.Driver = CockroachDBDriver
	if err := cfg.resolve(Overrides{BaselineOnMigrate: "1"}, true, func(string) (string, bool) { return "", false }, ForLint); err != nil || cfg.Migrations.BaselineOnMigrate != "1" {
		t.Fatalf("unsupported baseline lost: %v", err)
	}
	for _, db := range []Database{
		{Driver: CockroachDBDriver, DSN: "postgresql://fixture:private-password@127.0.0.1:1/app?gomigrate_schema=public"},
		{Driver: "postgres", DSN: "cockroachdb://fixture:private-password@127.0.0.1:1/app?gomigrate_schema=public"},
		{DSN: "cockroachdb://127.0.0.1/app?gomigrate_schema=public"},
	} {
		pool, _, err := Open(t.Context(), db)
		if pool != nil || !errors.Is(err, ErrCockroachDBConfig) || strings.Contains(err.Error(), "private-password") {
			t.Fatalf("generic executor accepted native profile: %v", err)
		}
	}
}

func TestCockroachURISelectsVerifiedTargetAndExplicitCredentials(t *testing.T) {
	noCockroachService(t)
	for _, tc := range []struct {
		dsn, host, database, schema, user, password string
		port                                        uint16
		plain                                       bool
	}{
		{dsn: "cockroachdb://db.example/App?gomigrate_schema=Warehouse", host: "db.example", database: "App", schema: "Warehouse", port: 26257},
		{dsn: "postgres://fixture@127.0.0.1:5544/app?gomigrate_schema=public&sslmode=disable", host: "127.0.0.1", database: "app", schema: "public", user: "fixture", port: 5544, plain: true},
		{dsn: "postgresql://fixture@[::1]:5544/app?gomigrate_schema=public&sslmode=disable", host: "::1", database: "app", schema: "public", user: "fixture", port: 5544, plain: true},
		{dsn: "cockroachdb://us%40er:p%3Ass%24@db.example/app?gomigrate_schema=public", host: "db.example", database: "app", schema: "public", user: "us@er", password: "p:ss$", port: 26257},
	} {
		cfg, schema, err := cockroachProfile.config(Database{Driver: CockroachDBDriver, DSN: tc.dsn})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Host != tc.host || cfg.Port != tc.port || cfg.Database != tc.database || schema != tc.schema || cfg.Password != tc.password || tc.user != "" && cfg.User != tc.user || len(cfg.Fallbacks) != 0 {
			t.Fatal("URI target or credentials changed")
		}
		if (cfg.TLSConfig == nil) != tc.plain || !tc.plain && (cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != tc.host) {
			t.Fatal("TLS downgraded or hostname verification omitted")
		}
		if _, present := cfg.RuntimeParams["gomigrate_schema"]; present {
			t.Fatal("private schema selector sent to server")
		}
	}
	cfg, _, err := cockroachProfile.config(Database{Driver: CockroachDBDriver, DSN: "cockroachdb://db.example/app?gomigrate_schema=public", User: "yaml-user", Password: "yaml-password", ConnectTimeout: 123 * time.Millisecond})
	if err != nil || cfg.User != "yaml-user" || cfg.Password != "yaml-password" || cfg.ConnectTimeout != 123*time.Millisecond {
		t.Fatal("explicit YAML credentials or timeout lost")
	}
}

func TestCockroachRejectsUnsafeOrAmbiguousURIWithoutDialing(t *testing.T) {
	noCockroachService(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, dsn := range []string{
		"postgresql://db.example/app", "cockroachdb://db.example/?gomigrate_schema=public", "cockroachdb://db.example/system?gomigrate_schema=public",
		"cockroachdb://db.example/app?gomigrate_schema=public&gomigrate_schema=other", "cockroachdb://db.example/app?gomigrate_schema=pg_catalog", "cockroachdb://db.example/app?gomigrate_schema=System", "cockroachdb://db.example/app?gomigrate_schema=crdb_internal", "cockroachdb://db.example/app?gomigrate_schema=other.public",
		"cockroachdb://db.example/app?gomigrate_schema=public&sslmode=prefer", "cockroachdb://db.example/app?gomigrate_schema=public&sslmode=require", "cockroachdb://db.example/app?gomigrate_schema=public&sslmode=verify-ca", "cockroachdb://db.example/app?gomigrate_schema=public&sslmode=disable",
		"cockroachdb://fixture:private-password@127.0.0.1/app?gomigrate_schema=public&sslmode=disable", "cockroachdb://:private-password@db.example/app?gomigrate_schema=public", "cockroachdb://db.example/app?gomigrate_schema=public&sslmode=disable&sslrootcert=private-path",
		"cockroachdb://db.example/app?gomigrate_schema=public&options=-csearch_path=private", "cockroachdb://db.example/app?gomigrate_schema=public&host=private-host", "cockroachdb://db.example/app?gomigrate_schema=public&dbname=private-db", "cockroachdb://db.example/app?gomigrate_schema=public&service=private-service",
		"cockroachdb://db.example/app?gomigrate_schema=public#private-fragment", "cockroachdb://db.example/app?gomigrate_schema=public&sslcert=private-cert", "cockroachdb://db.example:0/app?gomigrate_schema=public", "cockroachdb://db.example:65536/app?gomigrate_schema=public", "cockroachdb://db.example:/app?gomigrate_schema=public", "cockroachdb://::1/app?gomigrate_schema=public",
	} {
		pool, schema, err := OpenCockroachDB(ctx, Database{Driver: CockroachDBDriver, DSN: dsn})
		if pool != nil || schema != "" || !errors.Is(err, ErrCockroachDBConfig) || strings.Contains(err.Error(), "private-") {
			t.Fatalf("invalid URI accepted/leaked: %v", err)
		}
	}
	for _, change := range []func(*Database){
		func(d *Database) { d.Host = "private-host" }, func(d *Database) { d.Port = 26257 }, func(d *Database) { d.Name = "app" }, func(d *Database) { d.SSLMode = "disable" }, func(d *Database) { d.Params = map[string]string{"host": "private-host"} }, func(d *Database) {
			d.User = "fixture"
			d.Password = "private-password"
			d.DSN = "cockroachdb://127.0.0.1/app?gomigrate_schema=public&sslmode=disable"
		},
	} {
		db := Database{Driver: CockroachDBDriver, DSN: "cockroachdb://db.example/app?gomigrate_schema=public"}
		change(&db)
		if _, _, err := OpenCockroachDB(ctx, db); !errors.Is(err, ErrCockroachDBConfig) {
			t.Fatalf("ignored YAML setting accepted: %v", err)
		}
	}
}

func TestCockroachDoesNotImportAmbientTargetOrTLSFiles(t *testing.T) {
	noCockroachService(t)
	for key, value := range map[string]string{"PGHOST": "private-host", "PGPORT": "1", "PGDATABASE": "private-db", "PGPASSWORD": "private-password", "PGPASSFILE": "private-passfile", "PGSSLMODE": "disable", "PGSSLCERT": "private-cert", "PGSSLKEY": "private-key", "PGSSLROOTCERT": "private-root", "PGOPTIONS": "-c search_path=private", "PGAPPNAME": "private-app"} {
		t.Setenv(key, value)
	}
	cfg, _, err := cockroachProfile.config(Database{Driver: CockroachDBDriver, DSN: "cockroachdb://fixture@db.example/app?gomigrate_schema=public"})
	if err != nil || cfg.Host != "db.example" || cfg.Port != 26257 || cfg.Database != "app" || cfg.Password != "" || cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || !reflect.DeepEqual(cfg.RuntimeParams, map[string]string{"application_name": "gomigrate"}) {
		t.Fatalf("ambient settings affected verified target: %v", err)
	}
	for _, key := range []string{"PGSERVICE", "PGSERVICEFILE"} {
		t.Setenv(key, "private-service")
		if _, _, err := cockroachProfile.config(Database{Driver: CockroachDBDriver, DSN: "cockroachdb://fixture@db.example/app?gomigrate_schema=public"}); !errors.Is(err, ErrCockroachDBConfig) || strings.Contains(err.Error(), "private-service") {
			t.Fatalf("ambient service accepted/leaked: %v", err)
		}
		t.Setenv(key, "")
	}
}

func TestOpenCockroachPlaintextNeverSendsAmbientPassword(t *testing.T) {
	noCockroachService(t)
	t.Setenv("PGREQUIREAUTH", "")
	t.Setenv("PGCHANNELBINDING", "prefer")
	t.Setenv("PGPASSWORD", "private-env-password")
	listener := cockroachListener(t)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	passfile := filepath.Join(t.TempDir(), "pgpass")
	if err := os.WriteFile(passfile, []byte("127.0.0.1:"+port+":app:fixture:private-passfile-password\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGPASSFILE", passfile)
	type outcome struct {
		password string
		err      error
	}
	result := make(chan outcome, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			result <- outcome{err: err}
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		backend := pgproto3.NewBackend(conn, conn)
		if _, err := backend.ReceiveStartupMessage(); err != nil {
			result <- outcome{err: err}
			return
		}
		backend.Send(&pgproto3.AuthenticationCleartextPassword{})
		if err := backend.Flush(); err != nil {
			result <- outcome{err: err}
			return
		}
		message, err := backend.Receive()
		if err != nil {
			result <- outcome{err: err}
			return
		}
		password, ok := message.(*pgproto3.PasswordMessage)
		if !ok {
			result <- outcome{err: errors.New("expected password response")}
			return
		}
		result <- outcome{password: password.Password}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Error("authentication handler did not exit")
		}
	})
	pool, schema, err := OpenCockroachDB(t.Context(), Database{Driver: CockroachDBDriver, DSN: "cockroachdb://fixture@" + listener.Addr().String() + "/app?gomigrate_schema=public&sslmode=disable", ConnectTimeout: time.Second})
	if pool != nil || schema != "" || err == nil || errors.Is(err, ErrCockroachDBConfig) || strings.Contains(err.Error(), "private-") {
		t.Fatalf("runtime failure misclassified/leaked: %v", err)
	}
	got := <-result
	if got.err != nil || got.password != "" {
		t.Fatalf("ambient credential was sent or protocol failed: error=%v", got.err)
	}
}

func TestOpenCockroachCancellationClosesStartup(t *testing.T) {
	noCockroachService(t)
	listener := cockroachListener(t)
	started, handlerDone, openDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		defer close(handlerDone)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		backend := pgproto3.NewBackend(conn, conn)
		if _, err := backend.ReceiveStartupMessage(); err != nil {
			return
		}
		close(started)
		_, _ = io.Copy(io.Discard, conn)
	}()
	result := make(chan error, 1)
	go func() {
		defer close(openDone)
		pool, _, err := OpenCockroachDB(ctx, Database{Driver: CockroachDBDriver, DSN: "cockroachdb://fixture@" + listener.Addr().String() + "/app?gomigrate_schema=public&sslmode=disable", ConnectTimeout: 3 * time.Second})
		if pool != nil {
			_ = pool.Close()
		}
		result <- err
	}()
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		for _, done := range []<-chan struct{}{handlerDone, openDone} {
			select {
			case <-done:
			case <-time.After(6 * time.Second):
				t.Error("owned connection worker did not exit")
			}
		}
	})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("driver did not start authentication")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrCockroachDBConfig) {
			t.Fatalf("cancellation=%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled opener did not return")
	}
	select {
	case <-handlerDone:
	case <-time.After(time.Second):
		t.Fatal("startup socket remained open")
	}
}

func cockroachListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}
