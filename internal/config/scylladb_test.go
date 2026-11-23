// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestScyllaDBURIAndSharedPhysicalConnectionPolicy(t *testing.T) {
	for _, tc := range []struct {
		dsn, name, host, keyspace, user, password string
		port                                      int
		secure                                    bool
	}{
		{dsn: "scylladb://127.0.0.1/App", host: "127.0.0.1", keyspace: "App", port: 9042},
		{dsn: "scylladb://[::1]:9142/", name: "App", host: "::1", keyspace: "App", port: 9142},
		{dsn: "scylladbs://us%40er:p%3Ass%24@seed.example:9443/App", host: "seed.example", keyspace: "App", user: "us@er", password: "p:ss$", port: 9443, secure: true},
	} {
		c, err := parseScyllaDBConnection(Database{Driver: ScyllaDBDriver, DSN: tc.dsn, Name: tc.name})
		if err != nil || c.host != tc.host || c.keyspace != tc.keyspace || c.port != tc.port || c.tls != tc.secure || c.user != tc.user || c.password != tc.password {
			t.Fatalf("native URI policy mismatch: %v", err)
		}
		d := newCassandraDialer(c, []string{"127.0.0.1"})
		t.Cleanup(d.abort)
		cfg := cassandraCluster(c, []string{"127.0.0.1"}, d)
		if cfg.DisableInitialHostLookup || cfg.HostFilter != nil || cfg.ProtoVersion != 4 || cfg.HostDialer != d || cfg.Keyspace != tc.keyspace || cfg.NumConns != defaultMaxOpenConns || cfg.ConnectTimeout != defaultConnectTimeout || cfg.ReconnectionPolicy.GetMaxRetries() != 1 {
			t.Fatal("ScyllaDB lost bounded cluster discovery or CQLv4 startup")
		}
		if tc.secure && (d.tls == nil || d.tls.InsecureSkipVerify || d.tls.MinVersion < tls.VersionTLS12 || d.tls.RootCAs != nil) {
			t.Fatal("ScyllaDB TLS does not verify destinations using system roots")
		}
	}
}

func TestOpenScyllaDBRejectsInvalidAndOtherProductSettingsBeforeDial(t *testing.T) {
	base := Database{Driver: ScyllaDBDriver, DSN: "scylladb://127.0.0.1/App"}
	invalidDSNs := []string{
		"cassandra://127.0.0.1/App", "cassandras://127.0.0.1/App", "scylla://127.0.0.1/App", "cql://127.0.0.1/App",
		"scylladb:opaque", "scylladb:///App", "scylladb://127.0.0.1:/App", "scylladb://127.0.0.1:0/App", "scylladb://127.0.0.1:65536/App",
		"scylladb://::1/App", "scylladb://[::]/App", "scylladb://[seed.example]/App", "scylladb://bad_host/App",
		"scylladb://127.0.0.1/App?", "scylladb://127.0.0.1/App?ssl=false", "scylladb://127.0.0.1/App#private-fragment",
		"scylladb://127.0.0.1/", "scylladb://127.0.0.1/system", "scylladb://127.0.0.1/SYSTEM_auth", "scylladb://127.0.0.1/App%2Fother",
		"scylladb://private-user:private-password@127.0.0.1/App", "scylladbs://:private-password@127.0.0.1/App", "scylladbs://user:private%00password@127.0.0.1/App",
	}
	invalidFields := []func(*Database){
		func(d *Database) { d.Driver = CassandraDriver }, func(d *Database) { d.Name = "other" }, func(d *Database) { d.Host = "private-host" }, func(d *Database) { d.Port = 9042 },
		func(d *Database) { d.SSLMode = "disable" }, func(d *Database) { d.Cluster = "private-cluster" }, func(d *Database) { d.Params = map[string]string{"private-option": "private-value"} },
		func(d *Database) { d.User, d.Password = "private-user", "private-password" }, func(d *Database) { d.Password = "private-password" }, func(d *Database) { d.ConnectTimeout = -1 }, func(d *Database) { d.MaxOpenConns = -1 },
	}
	cases := make([]Database, 0, len(invalidDSNs)+len(invalidFields))
	for _, dsn := range invalidDSNs {
		db := base
		db.DSN = dsn
		cases = append(cases, db)
	}
	for _, change := range invalidFields {
		db := base
		change(&db)
		cases = append(cases, db)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for i, db := range cases {
		session, keyspace, err := OpenScyllaDB(ctx, db)
		if session != nil || keyspace != "" || !errors.Is(err, ErrScyllaDBConfig) || errors.Is(err, ErrCassandraConfig) || strings.Contains(err.Error(), "private-") {
			t.Fatalf("invalid case %d dialed, changed product, or leaked: %v", i, err)
		}
	}
	if _, _, err := OpenScyllaDB(nil, base); !errors.Is(err, ErrScyllaDBConfig) { //nolint:staticcheck // Exercise the public API's nil-context rejection.
		t.Fatalf("nil context accepted: %v", err)
	}
	if _, _, err := OpenScyllaDB(ctx, base); !errors.Is(err, context.Canceled) || errors.Is(err, ErrScyllaDBConfig) || errors.Is(err, errCassandraConnect) {
		t.Fatalf("startup cancellation changed product or classification: %v", err)
	}
	for _, scheme := range []string{"scylladb", "scylladbs"} {
		if _, _, err := OpenCassandra(ctx, Database{Driver: CassandraDriver, DSN: scheme + "://127.0.0.1/App"}); !errors.Is(err, ErrCassandraConfig) || errors.Is(err, ErrScyllaDBConfig) {
			t.Fatalf("Apache profile accepted ScyllaDB URI or changed config identity: %v", err)
		}
	}
}

func TestScyllaDBOfflineSelectionNeverExpandsCredentials(t *testing.T) {
	for _, scheme := range []string{"scylladb", "scylladbs"} {
		for _, use := range []Use{ForLint, ForCreate} {
			for _, driver := range []string{ScyllaDBDriver, ""} {
				db := Database{Driver: driver, DSN: scheme + "://${UNUSED_USER}:${UNUSED_PASSWORD}@not-a-server.invalid/App", Name: "${UNUSED_NAME}", Password: "${UNUSED_PASSWORD}"}
				if err := db.resolve(Overrides{}, true, func(key string) (string, bool) {
					if strings.HasPrefix(key, "UNUSED_") {
						t.Fatalf("offline selection expanded %s", key)
					}
					return "", false
				}, use); err != nil || !reflect.DeepEqual(db, Database{Driver: ScyllaDBDriver}) {
					t.Fatalf("offline profile=%+v error=%v", db, err)
				}
			}
		}
	}
	for _, scheme := range []string{"SCYLLADB", "SCYLLADBS"} {
		if inferDriver(scheme+"://db/App") != ScyllaDBDriver {
			t.Fatal("case-insensitive explicit driver inference missing")
		}
	}
	for _, dsn := range []string{"scylla://db/App", "cql://db/App", "schema.cql"} {
		if inferDriver(dsn) != "" {
			t.Fatal("inference widened beyond the explicit product schemes")
		}
	}
	cfg := Default()
	cfg.Database.Driver = ScyllaDBDriver
	if err := cfg.resolve(Overrides{BaselineOnMigrate: "1"}, true, func(string) (string, bool) { return "", false }, ForLint); err != nil || cfg.Migrations.BaselineOnMigrate != "1" {
		t.Fatalf("offline unsupported baseline was hidden: %v", err)
	}
}

func TestScyllaDBURIFieldAndProductSelectionPrecedence(t *testing.T) {
	lookup := func(key string) (string, bool) {
		if strings.HasPrefix(key, "UNUSED_") {
			t.Fatalf("superseded field expanded: %s", key)
		}
		return "", false
	}
	for _, scheme := range []string{"scylladb", "scylladbs"} {
		db := Database{Driver: CassandraDriver, Name: "${UNUSED_NAME}", User: "${UNUSED_USER}", Password: "${UNUSED_PASSWORD}"}
		if err := db.resolve(Overrides{DSN: scheme + "://user:literal%24password@seed/App"}, true, lookup, ForConnection); err != nil || db.Driver != ScyllaDBDriver || db.Name != "" || db.User != "" || db.Password != "" {
			t.Fatalf("higher-priority URI did not select only its product fields: %v", err)
		}
	}
	for _, tc := range []struct{ driver, scheme string }{{CassandraDriver, "scylladb"}, {ScyllaDBDriver, "cassandra"}} {
		db := Database{Driver: tc.driver, DSN: tc.scheme + "://127.0.0.1/App"}
		if err := db.resolve(Overrides{}, true, lookup, ForConnection); err != nil || db.Driver != tc.driver {
			t.Fatalf("same-priority URI changed explicit product: %v", err)
		}
		profile := cassandraProfile
		if tc.driver == ScyllaDBDriver {
			profile = scyllaDBProfile
		}
		if _, err := parseCQLConnection(db, profile); err == nil {
			t.Fatal("mismatched profile silently selected a compatible product")
		}
	}
	for _, use := range []Use{ForLint, ForConnection} {
		db := Database{Driver: ScyllaDBDriver, DSN: "scylladb://127.0.0.1/App"}
		if err := db.resolve(Overrides{Driver: "sqlite"}, true, lookup, use); err != nil || db.Driver != "sqlite" {
			t.Fatalf("higher-priority explicit SQL selection was overridden: %v", err)
		}
		for _, flag := range []bool{false, true} {
			db = Database{Driver: ScyllaDBDriver, DSN: "scylladb://127.0.0.1/App"}
			o := Overrides{}
			if flag {
				o.Cluster = "private-selector"
			} else {
				db.Cluster = "private-selector"
			}
			if err := db.resolve(o, true, lookup, use); !errors.Is(err, ErrScyllaDBConfig) || strings.Contains(err.Error(), "private-selector") {
				t.Fatalf("unsupported cluster accepted or leaked: %v", err)
			}
		}
	}
	db := Database{Driver: ScyllaDBDriver, DSN: "scylladbs://seed/URI", Name: "YAML"}
	if err := db.resolve(Overrides{}, true, lookup, ForDatabase); err != nil {
		t.Fatal(err)
	}
	if _, err := parseScyllaDBConnection(db); err == nil {
		t.Fatal("same-priority keyspace conflict was ignored")
	}
}

func TestScyllaDBEnvironmentPrecedenceAndSQLPoolExclusion(t *testing.T) {
	for _, tc := range []struct {
		name        string
		env         map[string]string
		overrides   Overrides
		explicit    bool
		driver, dsn string
	}{
		{name: "implicit database URL", env: map[string]string{EnvDatabaseURL: "scylladb://seed/URL"}, driver: ScyllaDBDriver, dsn: "scylladb://seed/URL"},
		{name: "explicit file ignores database URL", env: map[string]string{EnvDatabaseURL: "scylladb://seed/URL"}, explicit: true, driver: CassandraDriver, dsn: "cassandra://seed/YAML"},
		{name: "environment DSN", env: map[string]string{EnvDSN: "scylladb://seed/Env"}, explicit: true, driver: ScyllaDBDriver, dsn: "scylladb://seed/Env"},
		{name: "same-priority environment driver", env: map[string]string{EnvDSN: "scylladb://seed/Env", EnvDriver: CassandraDriver}, explicit: true, driver: CassandraDriver, dsn: "scylladb://seed/Env"},
		{name: "flag DSN wins", env: map[string]string{EnvDSN: "cassandra://seed/Env", EnvDriver: CassandraDriver}, overrides: Overrides{DSN: "scylladb://seed/Flag"}, explicit: true, driver: ScyllaDBDriver, dsn: "scylladb://seed/Flag"},
		{name: "same-priority flag driver", overrides: Overrides{Driver: CassandraDriver, DSN: "scylladb://seed/Flag"}, explicit: true, driver: CassandraDriver, dsn: "scylladb://seed/Flag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := Database{Driver: CassandraDriver, DSN: "cassandra://seed/YAML"}
			if err := db.resolve(tc.overrides, tc.explicit, func(key string) (string, bool) { value, ok := tc.env[key]; return value, ok }, ForConnection); err != nil || db.Driver != tc.driver || db.DSN != tc.dsn {
				t.Fatalf("product selection precedence changed: %+v %v", db, err)
			}
		})
	}
	for _, db := range []Database{
		{Driver: ScyllaDBDriver, DSN: "scylladb://127.0.0.1/App"},
		{DSN: "scylladbs://127.0.0.1/App"},
		{Driver: "sqlite", DSN: "scylladb://private-user:private-password@seed/App"},
	} {
		if driver, dsn, err := Resolve(db); driver != "" || dsn != "" || !errors.Is(err, ErrScyllaDBConfig) || strings.Contains(err.Error(), "private-") {
			t.Fatalf("native URI reached a SQL pool or exposed secrets: %v", err)
		}
	}
}

func TestOpenScyllaDBCancellationAndTimeoutJoinOwnedStartup(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "timeout"}[timeout], func(t *testing.T) {
			listener := cassandraTestListener(t)
			t.Logf("go-migrate config / cql_runner / scylladb-config-20261123 owns listener %s until startup test ends; cleanup closes it and joins workers", listener.Addr())
			started, finished := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(finished)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
				var header [9]byte
				if _, err = io.ReadFull(conn, header[:]); err != nil {
					return
				}
				close(started)
				_, _ = io.Copy(io.Discard, conn)
			}()
			ctx, cancel := context.WithCancel(t.Context())
			openDone := make(chan struct{})
			result := make(chan error, 1)
			t.Cleanup(func() {
				cancel()
				_ = listener.Close()
				for _, done := range []<-chan struct{}{finished, openDone} {
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Error("owned startup worker did not terminate")
					}
				}
			})
			db := Database{Driver: ScyllaDBDriver, DSN: "scylladb://" + listener.Addr().String() + "/App", ConnectTimeout: 2 * time.Second}
			if timeout {
				db.ConnectTimeout = 150 * time.Millisecond
			}
			go func() {
				defer close(openDone)
				s, _, err := OpenScyllaDB(ctx, db)
				if s != nil {
					s.Close()
				}
				result <- err
			}()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("ScyllaDB did not start native protocol handshake")
			}
			if !timeout {
				cancel()
			}
			want := context.Canceled
			if timeout {
				want = context.DeadlineExceeded
			}
			select {
			case err := <-result:
				if !errors.Is(err, want) || !errors.Is(err, errScyllaDBConnect) || errors.Is(err, ErrScyllaDBConfig) || errors.Is(err, errCassandraConnect) {
					t.Fatalf("startup cancellation changed product or classification: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("ScyllaDB startup outlived its bound")
			}
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("owned startup socket remained open")
			}
		})
	}
}
