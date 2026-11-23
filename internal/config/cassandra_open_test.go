// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

func TestCassandraConnectionURIAndPolicy(t *testing.T) {
	for _, tc := range []struct {
		dsn, name, host, keyspace, user, password string
		port                                      int
		secure                                    bool
	}{
		{dsn: "cassandra://127.0.0.1/App", host: "127.0.0.1", keyspace: "App", port: 9042},
		{dsn: "cassandra://[::1]:9142/", name: "App", host: "::1", keyspace: "App", port: 9142},
		{dsn: "cassandras://us%40er:p%3Ass%24@seed.example:9443/App", host: "seed.example", keyspace: "App", user: "us@er", password: "p:ss$", port: 9443, secure: true},
	} {
		c, err := parseCassandraConnection(Database{Driver: CassandraDriver, DSN: tc.dsn, Name: tc.name})
		if err != nil || c.host != tc.host || c.keyspace != tc.keyspace || c.port != tc.port || c.tls != tc.secure || c.user != tc.user || c.password != tc.password {
			t.Fatalf("URI policy mismatch: %v", err)
		}
		d := newCassandraDialer(c, []string{"127.0.0.1"})
		cfg := cassandraCluster(c, []string{"127.0.0.1"}, d)
		if cfg.DisableInitialHostLookup || cfg.HostFilter != nil || cfg.ProtoVersion != 4 || cfg.HostDialer != d || cfg.Keyspace != tc.keyspace || cfg.NumConns != defaultMaxOpenConns || cfg.ConnectTimeout != defaultConnectTimeout || cfg.Logger == nil {
			t.Fatal("connection policy lost discovery, scope, bounds or quiet logger")
		}
		if cfg.ReconnectionPolicy.GetMaxRetries() != 1 {
			t.Fatal("driver needs exactly one initial pool connection attempt")
		}
		if tc.secure && (d.tls == nil || d.tls.InsecureSkipVerify || d.tls.MinVersion < tls.VersionTLS12) {
			t.Fatal("TLS policy does not verify destinations")
		}
		d.abort()
	}
}

func TestOpenCassandraRejectsConfigurationBeforeDial(t *testing.T) {
	base := Database{Driver: CassandraDriver, DSN: "cassandra://127.0.0.1/App"}
	cases := make([]Database, 0, 32)
	for _, dsn := range []string{
		"cql://127.0.0.1/App", "cassandra:opaque", "cassandra:///App", "cassandra://127.0.0.1:/App",
		"cassandra://127.0.0.1:0/App", "cassandra://127.0.0.1:65536/App", "cassandra://::1/App", "cassandra://[::]/App", "cassandra://[seed.example]/App",
		"cassandra://127.0.0.1/App?", "cassandra://127.0.0.1/App?ssl=false", "cassandra://127.0.0.1/App#private-fragment",
		"cassandra://127.0.0.1/", "cassandra://127.0.0.1/system", "cassandra://127.0.0.1/SYSTEM_auth",
		"cassandra://127.0.0.1/App%2Fother", "cassandra://127.0.0.1/Keyspace", "cassandra://127.0.0.1/" + strings.Repeat("x", 49),
		"cassandra://private-user:private-password@127.0.0.1/App", "cassandras://:private-password@127.0.0.1/App",
		"cassandras://user:private%00password@127.0.0.1/App", "cassandra://bad_host/App",
	} {
		db := base
		db.DSN = dsn
		cases = append(cases, db)
	}
	for _, change := range []func(*Database){
		func(d *Database) { d.User, d.Password = "private-user", "private-password" },
		func(d *Database) { d.Password = "private-password" },
		func(d *Database) { d.Name = "other" },
		func(d *Database) { d.Host = "private-host" },
		func(d *Database) { d.Port = 9042 },
		func(d *Database) { d.SSLMode = "disable" },
		func(d *Database) { d.Params = map[string]string{"private-setting": "private-value"} },
		func(d *Database) { d.Cluster = "private-cluster" },
		func(d *Database) { d.Driver = "sqlite" },
		func(d *Database) { d.MaxOpenConns = -1 },
		func(d *Database) { d.ConnectTimeout = -1 },
	} {
		db := base
		change(&db)
		cases = append(cases, db)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i, db := range cases {
		session, keyspace, err := OpenCassandra(ctx, db)
		if session != nil || keyspace != "" || !errors.Is(err, ErrCassandraConfig) || strings.Contains(err.Error(), "private-") {
			t.Fatalf("invalid case %d accepted, dialed or leaked: %v", i, err)
		}
	}
	if _, _, err := OpenCassandra(nil, base); !errors.Is(err, ErrCassandraConfig) { //nolint:staticcheck // Verify the public API rejects a nil context.
		t.Fatalf("nil context accepted: %v", err)
	}
	if _, _, err := OpenCassandra(ctx, base); !errors.Is(err, context.Canceled) || errors.Is(err, ErrCassandraConfig) {
		t.Fatalf("cancellation misclassified: %v", err)
	}
}

func TestCassandraStartupDetachesFromReturnedConnections(t *testing.T) {
	c := cassandraConnection{host: "127.0.0.1", port: 9042, timeout: time.Second}
	d := newCassandraDialer(c, []string{c.host})
	local, peer := net.Pipe()
	t.Cleanup(func() {
		_ = local.Close()
		_ = peer.Close()
	})
	d.connections[local] = struct{}{}
	tracked := &cassandraTrackedConn{Conn: local, owner: d}
	if !d.detach(context.Background()) {
		t.Fatal("successful startup did not detach")
	}
	d.abort() // A late startup cancellation must not close the returned pool.
	_ = local.SetDeadline(time.Now().Add(time.Second))
	_ = peer.SetDeadline(time.Now().Add(time.Second))
	written := make(chan error, 1)
	go func() {
		_, err := tracked.Write([]byte("alive"))
		written <- err
	}()
	var data [5]byte
	_, readErr := io.ReadFull(peer, data[:])
	writeErr := <-written
	if readErr != nil || writeErr != nil || string(data[:]) != "alive" {
		t.Fatalf("startup context retained returned connection: read=%v write=%v", readErr, writeErr)
	}
	if err := tracked.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCassandraURIOverrideSelectsOnlyUsedYAMLFields(t *testing.T) {
	for _, scheme := range []string{"cassandra", "cassandras"} {
		if inferDriver(strings.ToUpper(scheme)+"://seed/App") != CassandraDriver {
			t.Fatal("secure or case-insensitive driver hint missing")
		}
		db := Database{Driver: "sqlite", Name: "${UNUSED_NAME}", User: "${UNUSED_USER}", Password: "${UNUSED_PASSWORD}"}
		err := db.resolve(Overrides{DSN: scheme + "://user:literal%24password@seed/App"}, true, func(key string) (string, bool) {
			if strings.HasPrefix(key, "UNUSED_") {
				t.Fatalf("superseded YAML field expanded: %s", key)
			}
			return "", false
		}, ForConnection)
		if err != nil || db.Driver != CassandraDriver || db.Name != "" || db.User != "" || db.Password != "" {
			t.Fatalf("URI precedence changed: %v", err)
		}
	}
	db := Database{Driver: CassandraDriver, DSN: "cassandras://seed/URI", Name: "YAML"}
	if err := db.resolve(Overrides{}, true, func(string) (string, bool) { return "", false }, ForDatabase); err != nil {
		t.Fatal(err)
	}
	if _, err := parseCassandraConnection(db); err == nil {
		t.Fatal("same-priority conflicting keyspace silently selected")
	}
}

func TestOpenCassandraCancellationClosesStartupConnection(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(strconv.FormatBool(timeout), func(t *testing.T) {
			listener := cassandraTestListener(t)
			started, finished := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(finished)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				var header [9]byte
				if _, err := io.ReadFull(conn, header[:]); err != nil {
					return
				}
				close(started)
				_, _ = io.Copy(io.Discard, conn)
			}()
			ctx, cancel := context.WithCancel(context.Background())
			openDone := make(chan struct{})
			t.Cleanup(func() {
				cancel()
				_ = listener.Close()
				for _, done := range []<-chan struct{}{finished, openDone} {
					select {
					case <-done:
					case <-time.After(6 * time.Second):
						t.Error("owned startup worker did not terminate")
					}
				}
			})
			db := Database{Driver: CassandraDriver, DSN: "cassandra://" + listener.Addr().String() + "/App", ConnectTimeout: 3 * time.Second}
			if timeout {
				db.ConnectTimeout = 150 * time.Millisecond
			}
			result := make(chan error, 1)
			go func() {
				defer close(openDone)
				s, _, err := OpenCassandra(ctx, db)
				if s != nil {
					s.Close()
				}
				result <- err
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("driver did not start native handshake")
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
				if !errors.Is(err, want) || errors.Is(err, ErrCassandraConfig) {
					t.Fatalf("startup error=%v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("OpenCassandra did not join canceled startup")
			}
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("startup socket remains open")
			}
		})
	}
}

// Model a deadline whose timer callback has not yet delivered Done/Err. The
// standard driver's own handshake timer can expire in precisely this window.
type cassandraDelayedDeadline struct {
	context.Context
	deadline time.Time
}

func (c cassandraDelayedDeadline) Deadline() (time.Time, bool) { return c.deadline, true }

func TestCassandraStartupCannotDetachPastDeadline(t *testing.T) {
	c := cassandraConnection{host: "127.0.0.1", port: 9042, timeout: time.Second}
	d := newCassandraDialer(c, []string{c.host})
	local, peer := net.Pipe()
	t.Cleanup(func() {
		d.abort()
		_ = local.Close()
		_ = peer.Close()
	})
	d.connections[local] = struct{}{}
	ctx := cassandraDelayedDeadline{Context: context.Background(), deadline: time.Now().Add(-time.Second)}
	if d.detach(ctx) {
		t.Fatal("expired startup detached and returned live connections")
	}
	d.abort()
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	var data [1]byte
	if _, err := peer.Read(data[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("expired startup socket was not closed: %v", err)
	}
}

func TestOpenCassandraClassifiesElapsedDeadlineBeforeNotification(t *testing.T) {
	for _, elapsed := range []bool{false, true} {
		t.Run(strconv.FormatBool(elapsed), func(t *testing.T) {
			listener := cassandraTestListener(t)
			t.Logf("owned Cassandra startup fixture: %s; release after native handshake failure", listener.Addr())
			deadline := time.Now().Add(30 * time.Second)
			if elapsed {
				deadline = time.Now().Add(300 * time.Millisecond)
			}
			stop, finished := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(finished)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
				var header [9]byte
				if _, err := io.ReadFull(conn, header[:]); err != nil {
					return
				}
				if elapsed {
					timer := time.NewTimer(time.Until(deadline))
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-stop:
						return
					}
				}
				// EOF ends the driver's handshake; retain the peer read side to
				// observe that failed startup closes its own socket as well.
				_ = conn.(*net.TCPConn).CloseWrite()
				_, _ = io.Copy(io.Discard, conn)
			}()
			t.Cleanup(func() {
				close(stop)
				_ = listener.Close()
				select {
				case <-finished:
				case <-time.After(4 * time.Second):
					t.Error("owned delayed-deadline handler did not terminate")
				}
			})
			ctx := cassandraDelayedDeadline{Context: context.Background(), deadline: deadline}
			db := Database{Driver: CassandraDriver, DSN: "cassandra://" + listener.Addr().String() + "/App", ConnectTimeout: 2 * time.Second}
			session, keyspace, err := OpenCassandra(ctx, db)
			if session != nil {
				session.Close()
			}
			if session != nil || keyspace != "" || !errors.Is(err, errCassandraConnect) || errors.Is(err, ErrCassandraConfig) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) != elapsed {
				t.Fatalf("elapsed=%v startup error=%v", elapsed, err)
			}
			if !elapsed && err.Error() != errCassandraConnect.Error() {
				t.Fatalf("early handshake error was not sanitized: %v", err)
			}
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("failed startup socket remains open")
			}
		})
	}
}

func cassandraTestListener(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func TestCassandraTLSVerifiesSeedAndDiscoveredPeer(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "seed.example"}, DNSNames: []string{"seed.example"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                   string
		seed, trusted, success bool
	}{
		{"DNS seed", true, true, true}, {"discovered IP lacks SAN", false, true, false}, {"untrusted certificate", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := cassandraTestListener(t)
			done := make(chan struct{})
			go func() {
				defer close(done)
				raw, e := l.Accept()
				if e != nil {
					return
				}
				defer func() { _ = raw.Close() }()
				_ = raw.SetDeadline(time.Now().Add(3 * time.Second))
				server := tls.Server(raw, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
				_ = server.Handshake()
			}()
			t.Cleanup(func() {
				_ = l.Close()
				select {
				case <-done:
				case <-time.After(4 * time.Second):
					t.Error("owned TLS handler did not terminate")
				}
			})
			port := l.Addr().(*net.TCPAddr).Port
			c := cassandraConnection{host: "seed.example", port: port, tls: true, timeout: time.Second}
			seeds := []string(nil)
			if tc.seed {
				seeds = []string{"127.0.0.1"}
			}
			d := newCassandraDialer(c, seeds)
			t.Cleanup(d.abort)
			if tc.trusted {
				d.tls.RootCAs = x509.NewCertPool()
				d.tls.RootCAs.AddCert(cert)
			}
			host, e := gocql.NewHostInfoFromAddrPort(net.ParseIP("127.0.0.1"), port)
			if e != nil {
				t.Fatal(e)
			}
			conn, e := d.DialHost(context.Background(), host)
			if conn != nil {
				_ = conn.Conn.Close()
			}
			if (e == nil) != tc.success {
				t.Fatalf("TLS result success=%v error=%v", tc.success, e)
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("TLS handler did not exit")
			}
		})
	}
}
