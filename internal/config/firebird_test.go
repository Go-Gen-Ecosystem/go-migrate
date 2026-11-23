// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFirebirdURIAndFixedSecurityProfile(t *testing.T) {
	for _, target := range []string{"/app", "/orders-prod", "/_app2", "/var/lib/firebird/app.fdb", "/C:/Databases/app.fdb"} {
		db := Database{Driver: FirebirdDriver, DSN: "firebird://us%40er:p%3Ass%24@localhost" + target, User: "unused", Password: "unused"}
		dsn, err := firebirdDSN(db)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(dsn)
		if err != nil || u.Path != target || u.Host != "localhost:3050" || u.User.Username() != "us@er" {
			t.Fatalf("selected Firebird target or user changed: %v", err)
		}
		if password, _ := u.User.Password(); password != "p:ss$" {
			t.Fatal("literal URI password changed")
		}
		for key, want := range firebirdSecurityOptions {
			if got := u.Query().Get(key); got != want {
				t.Fatalf("security option %s=%q want=%q", key, got, want)
			}
		}
		if u.Query().Get("cancel_hard_drop") != "true" || u.Query().Get("cancel_hard_drop_grace") != "1000" {
			t.Fatal("native cancellation lost its hard bound")
		}
		connector, err := newFirebirdConnector(dsn, time.Second)
		if err != nil || !strings.Contains(reflect.TypeOf(connector.Driver()).Elem().PkgPath(), "nakagami/firebirdsql") {
			t.Fatalf("not the real pure-Go Firebird driver: %v", err)
		}
	}
	dsn, err := firebirdDSN(Database{Driver: FirebirdDriver, DSN: "firebird://[::1]:3051/app", User: "yaml-user", Password: "yaml-password"})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Host != "[::1]:3051" || u.User.Username() != "yaml-user" {
		t.Fatalf("IPv6 or separate credentials changed: %v", err)
	}
}

func TestOpenFirebirdRejectsInvalidConfigurationBeforeConnecting(t *testing.T) {
	base := Database{Driver: FirebirdDriver, DSN: "firebird://user:password@127.0.0.1/app"}
	cases := make([]Database, 0, 40)
	for _, dsn := range []string{
		"user:password@127.0.0.1/app", "postgres://user:password@127.0.0.1/app", "firebird:app",
		"firebird://user:password@/app", "firebird://user:password@127.0.0.1:/app", "firebird://user:password@127.0.0.1:0/app",
		"firebird://user:password@127.0.0.1:65536/app", "firebird://user:password@::1/app", "firebird://user:password@[::]/app",
		"firebird://user:password@127.0.0.1/", "firebird://user:password@127.0.0.1/app.fdb", "firebird://user:password@127.0.0.1//var/app.fdb",
		"firebird://user:password@127.0.0.1/var/../app.fdb", "firebird://user:password@127.0.0.1/var/app:other.fdb",
		"firebird://user:password@127.0.0.1/var%2Fapp.fdb", "firebird://user:password@127.0.0.1/C%3A/data/app.fdb",
		"firebird://user:password@127.0.0.1/var%5Capp.fdb", "firebird://user:password@127.0.0.1/app%00",
		"firebird://user:password@127.0.0.1/app#private-fragment", "firebird://user:password@127.0.0.1/app?",
		"firebird://user:password@127.0.0.1/app?role=private-role", "firebird://user:password@127.0.0.1/app?database=other",
		"firebird://user:password@127.0.0.1/app?wire_crypt=true", "firebird://user:password@127.0.0.1/app?auth_plugin_list=Srp256,Srp",
		"firebird://user:password@127.0.0.1/app?charset=NONE", "firebird://user:password@127.0.0.1/app?wire_crypt_plugin=Arc4",
		"firebird://user:password@127.0.0.1/app?charset=UTF8&charset=UTF8", "firebird://user:password@127.0.0.1/app?CHARSET=UTF8",
		"firebird://127.0.0.1/app", "firebird://user@127.0.0.1/app", "firebird://:password@127.0.0.1/app",
	} {
		db := base
		db.DSN = dsn
		cases = append(cases, db)
	}
	for _, change := range []func(*Database){
		func(d *Database) { d.Driver = "postgres" },
		func(d *Database) { d.Host = "other" },
		func(d *Database) { d.Port = 3050 },
		func(d *Database) { d.Name = "other" },
		func(d *Database) { d.SSLMode = "disable" },
		func(d *Database) { d.Cluster = "other" },
		func(d *Database) { d.Params = map[string]string{"role": "private-role"} },
		func(d *Database) { d.ConnectTimeout = -1 },
		func(d *Database) { d.MaxOpenConns = -1 },
	} {
		db := base
		change(&db)
		cases = append(cases, db)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for i, db := range cases {
		pool, err := OpenFirebird(ctx, db)
		if pool != nil || !errors.Is(err, ErrFirebirdConfig) || errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "private-") || strings.Contains(err.Error(), "password") {
			t.Fatalf("invalid case %d dialed or exposed input: %v", i, err)
		}
	}
	if _, err := OpenFirebird(nil, base); !errors.Is(err, ErrFirebirdConfig) { //nolint:staticcheck // Verify the public nil-context guard.
		t.Fatalf("nil context accepted: %v", err)
	}
	for _, db := range []Database{base, {Driver: "postgres", DSN: base.DSN}, {Driver: FirebirdDriver, DSN: "postgres://user:password@127.0.0.1/app"}} {
		if _, _, err := Resolve(db); !errors.Is(err, ErrFirebirdConfig) {
			t.Fatalf("native profile reached generic SQL executor: %v", err)
		}
	}
}

func TestFirebirdResolutionKeepsLintCredentialFreeAndUsesExistingPrecedence(t *testing.T) {
	lookup := func(key string) (string, bool) {
		if strings.HasPrefix(key, "UNUSED_") {
			t.Fatalf("unused credential/target field expanded: %s", key)
		}
		return "", false
	}
	for _, name := range []string{"", FirebirdDriver} {
		cfg := Config{Database: Database{Driver: name, DSN: "firebird://${UNUSED_USER}:${UNUSED_PASSWORD}@host/app", Password: "${UNUSED_PASSWORD}"}}
		if err := cfg.resolve(Overrides{BaselineOnMigrate: "1"}, true, lookup, ForLint); err != nil || cfg.Database.Driver != FirebirdDriver || cfg.Database.DSN != "" || cfg.Database.Password != "" || cfg.Migrations.BaselineOnMigrate != "1" {
			t.Fatalf("offline lint requested credentials or lost native selectors: %v", err)
		}
	}
	db := Database{Driver: "sqlite", Name: "${UNUSED_NAME}", User: "${UNUSED_USER}", Password: "${UNUSED_PASSWORD}"}
	if err := db.resolve(Overrides{DSN: "firebird://user:literal%24password@host/app"}, true, lookup, ForDatabase); err != nil || db.Driver != FirebirdDriver || db.Name != "" || db.User != "" || db.Password != "" {
		t.Fatalf("selected URI did not supersede unused YAML: %v", err)
	}
	if _, err := firebirdDSN(db); err != nil {
		t.Fatal(err)
	}
	db = Database{Driver: FirebirdDriver}
	if err := db.resolve(Overrides{}, true, env(map[string]string{EnvDSN: "postgres://host/app"}), ForDatabase); err != nil || db.Driver != "postgres" {
		t.Fatalf("higher-priority DSN no longer selects its driver: %v", err)
	}
	if err := (&Database{Driver: FirebirdDriver, Cluster: "unsupported"}).resolve(Overrides{}, true, lookup, ForLint); !errors.Is(err, ErrFirebirdConfig) {
		t.Fatalf("native cluster selector was ignored: %v", err)
	}
}

func TestOpenFirebirdCancellationClosesNativeStartupSocket(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(strconv.FormatBool(deadline), func(t *testing.T) {
			listener := cassandraTestListener(t)
			t.Logf("owned Firebird native handshake fixture: %s; cleanup=listener/socket close and worker join", listener.Addr())
			started, finished := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(finished)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				var opcode [4]byte
				if _, err := io.ReadFull(conn, opcode[:]); err != nil {
					return
				}
				close(started)
				_, _ = io.Copy(io.Discard, conn)
			}()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			openDone := make(chan struct{})
			t.Cleanup(func() {
				cancel()
				_ = listener.Close()
				for _, done := range []<-chan struct{}{finished, openDone} {
					select {
					case <-done:
					case <-time.After(6 * time.Second):
						t.Error("owned Firebird startup worker did not terminate")
					}
				}
			})
			db := Database{Driver: FirebirdDriver, DSN: "firebird://private-user:private-password@" + listener.Addr().String() + "/private_database", ConnectTimeout: 3 * time.Second}
			if deadline {
				db.ConnectTimeout = 150 * time.Millisecond
			}
			result := make(chan error, 1)
			go func() {
				defer close(openDone)
				pool, err := OpenFirebird(ctx, db)
				if pool != nil {
					_ = pool.Close()
				}
				result <- err
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("real Firebird driver did not begin its handshake")
			}
			want := context.Canceled
			if deadline {
				want = context.DeadlineExceeded
			} else {
				cancel()
			}
			select {
			case err := <-result:
				if !errors.Is(err, ErrFirebirdConnect) || !errors.Is(err, want) || errors.Is(err, ErrFirebirdConfig) || strings.Contains(err.Error(), "private-") || strings.Contains(err.Error(), "private_database") {
					t.Fatalf("startup error leaked or lost cancellation: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("native Firebird startup exceeded its cancellation budget")
			}
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("native startup socket remained open")
			}
		})
	}
}

type firebirdTestConnector struct {
	values                      []driver.Value
	failReconnect               bool
	connects, closes, rollbacks atomic.Int32
}

func (c *firebirdTestConnector) Driver() driver.Driver { return c }
func (*firebirdTestConnector) Open(string) (driver.Conn, error) {
	return nil, errors.ErrUnsupported
}
func (c *firebirdTestConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if c.connects.Add(1) > 1 && c.failReconnect {
		return nil, errors.New("private-password@private-host/private-database")
	}
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("connection has no budget")
	}
	return &firebirdTestConn{owner: c}, nil
}

type firebirdTestConn struct{ owner *firebirdTestConnector }

func (*firebirdTestConn) Prepare(string) (driver.Stmt, error) { return nil, errors.ErrUnsupported }
func (c *firebirdTestConn) Close() error                      { c.owner.closes.Add(1); return nil }
func (*firebirdTestConn) WireCipher() string                  { return "ChaCha64" }
func (c *firebirdTestConn) Begin() (driver.Tx, error)         { return &firebirdTestTx{owner: c.owner}, nil }
func (c *firebirdTestConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return c.Begin()
}
func (*firebirdTestConn) Ping(context.Context) error { return nil }
func (c *firebirdTestConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if query != firebirdConnectionQuery {
		return nil, errors.ErrUnsupported
	}
	return &firebirdTestRows{values: c.owner.values}, nil
}

type firebirdTestTx struct{ owner *firebirdTestConnector }

func (*firebirdTestTx) Commit() error { return errors.ErrUnsupported }
func (tx *firebirdTestTx) Rollback() error {
	tx.owner.rollbacks.Add(1)
	return nil
}

type firebirdTestRows struct {
	values []driver.Value
	done   bool
}

func (*firebirdTestRows) Columns() []string {
	return []string{"auth", "encrypted", "cipher", "charset", "dialect"}
}
func (*firebirdTestRows) Close() error { return nil }
func (r *firebirdTestRows) Next(values []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	copy(values, r.values)
	return nil
}

func TestFirebirdPoolChecksProfileAndSanitizesDeferredReconnect(t *testing.T) {
	good := []driver.Value{"Srp256", int64(1), "ChaCha64", "UTF8", int64(3)}
	for _, change := range []struct {
		name  string
		index int
		value driver.Value
	}{
		{"auth downgrade", 0, "Srp"}, {"plaintext", 1, int64(0)}, {"cipher mismatch", 2, "Arc4"},
		{"charset", 3, "NONE"}, {"dialect", 4, int64(1)},
	} {
		t.Run(change.name, func(t *testing.T) {
			values := append([]driver.Value(nil), good...)
			values[change.index] = change.value
			inner := &firebirdTestConnector{values: values}
			connector := &firebirdConnector{Connector: inner, timeout: time.Second}
			conn, err := connector.Connect(t.Context())
			if conn != nil || !errors.Is(err, ErrFirebirdConnect) || inner.closes.Load() != 1 || inner.rollbacks.Load() != 1 {
				t.Fatalf("incompatible negotiated profile admitted: %v", err)
			}
		})
	}
	inner := &firebirdTestConnector{values: good, failReconnect: true}
	pool := sql.OpenDB(&firebirdConnector{Connector: inner, timeout: time.Second})
	pool.SetMaxIdleConns(0)
	t.Cleanup(func() { _ = pool.Close() })
	if err := pool.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := pool.PingContext(t.Context()); !errors.Is(err, ErrFirebirdConnect) || strings.Contains(err.Error(), "private-") || inner.connects.Load() != 2 || inner.closes.Load() != 1 || inner.rollbacks.Load() != 1 {
		t.Fatalf("deferred pool connection lost verification or leaked input: %v", err)
	}
}
