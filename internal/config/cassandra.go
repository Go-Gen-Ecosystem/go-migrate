// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"cmp"
	"context"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlname"
)

var (
	errCassandraURI     = errors.New("invalid Cassandra connection URI")
	errCassandraConnect = errors.New("cannot connect to Cassandra")
)

// ErrCassandraConfig identifies invalid Cassandra connection settings. It
// excludes transport, authentication and server failures.
var ErrCassandraConfig = errors.New("invalid Cassandra connection configuration")

type cassandraConnection struct {
	host, keyspace, user, password string
	port                           int
	tls                            bool
	timeout                        time.Duration
	connections                    int
}

func isCassandraScheme(scheme string) bool {
	return scheme == "cassandra" || scheme == "cassandras"
}

// OpenCassandra connects using the official driver's native discovery. The
// caller owns the returned session and must Close it. MaxOpenConns limits
// connections per discovered host; the driver also maintains a control
// connection. Credentials require cassandras (verified TLS with system roots).
// DNS seed certificates are checked against that seed name; other discovered
// endpoints must have certificates valid for their advertised IP addresses.
func OpenCassandra(ctx context.Context, db Database) (*gocql.Session, string, error) {
	c, err := parseCassandraConnection(db)
	if err != nil {
		return nil, "", errors.Join(ErrCassandraConfig, err)
	}
	if ctx == nil {
		return nil, "", errors.Join(ErrCassandraConfig, errors.New("a Cassandra connection requires a context"))
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if err := cassandraStartupError(ctx); err != nil {
		return nil, "", errors.Join(errCassandraConnect, err)
	}
	seeds, err := cassandraSeeds(ctx, c.host)
	if err != nil {
		return nil, "", errors.Join(errCassandraConnect, cassandraStartupError(ctx))
	}
	dialer := newCassandraDialer(c, seeds)
	stop := context.AfterFunc(ctx, dialer.abort)
	cfg := cassandraCluster(c, seeds, dialer)
	session, err := cfg.CreateSession()
	if err != nil {
		cause := cassandraStartupError(ctx)
		stop()
		dialer.abort()
		return nil, "", errors.Join(errCassandraConnect, cause)
	}
	// Detach under the same lock used by the cancellation callback. A
	// canceled startup never returns a live, partially initialized pool.
	ready := dialer.detach(ctx)
	stop()
	if !ready {
		dialer.abort()
		session.Close()
		return nil, "", errors.Join(errCassandraConnect, cassandraStartupError(ctx))
	}
	return session, c.keyspace, nil
}

func cassandraStartupError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// A driver deadline can fire before the context timer delivers cancellation.
	// Check the same budget without reclassifying an earlier connection failure.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func parseCassandraConnection(db Database) (cassandraConnection, error) {
	var c cassandraConnection
	if !strings.EqualFold(db.Driver, CassandraDriver) || db.Host != "" || db.Port != 0 || db.SSLMode != "" || db.Cluster != "" || len(db.Params) != 0 {
		return c, errors.New("configure Cassandra host and TLS in the connection URI; host, port, sslmode, cluster and params are not supported")
	}
	if db.ConnectTimeout < 0 || db.MaxOpenConns < 0 {
		return c, errors.New("the Cassandra connection timeout and pool size must be nonnegative")
	}
	u, err := url.Parse(db.DSN)
	if err != nil || !isCassandraScheme(u.Scheme) || u.Opaque != "" || strings.Contains(db.DSN, "#") || u.RawQuery != "" || u.ForceQuery || u.Hostname() == "" {
		return c, errCassandraURI
	}
	host := u.Hostname()
	if strings.HasSuffix(u.Host, ":") || strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "[") || strings.HasPrefix(u.Host, "[") && net.ParseIP(host) == nil || !validNativeTCPHost(host) {
		return c, errCassandraURI
	}
	c.host, c.port, c.tls = host, 9042, u.Scheme == "cassandras"
	if port := u.Port(); port != "" {
		p, err := strconv.ParseUint(port, 10, 16)
		if err != nil || p == 0 {
			return c, errCassandraURI
		}
		c.port = int(p)
	}
	c.keyspace = strings.TrimPrefix(u.Path, "/")
	if c.keyspace == "" {
		c.keyspace = db.Name
	} else if db.Name != "" && db.Name != c.keyspace {
		return c, errors.New("the Cassandra URI and database.name select different keyspaces")
	}
	if !cqlname.ValidKeyspace(c.keyspace) {
		return c, errors.New("select an explicit Cassandra application keyspace in the URI or database.name")
	}
	c.user, c.password = db.User, db.Password
	if u.User != nil {
		c.user = u.User.Username()
		c.password, _ = u.User.Password()
		if c.user == "" {
			return c, errors.New("the Cassandra URI credentials require a username")
		}
	}
	if c.user == "" && c.password != "" || !utf8.ValidString(c.user) || !utf8.ValidString(c.password) || strings.ContainsRune(c.user, 0) || strings.ContainsRune(c.password, 0) {
		return c, errors.New("invalid Cassandra credentials")
	}
	if !c.tls && (u.User != nil || c.user != "" || c.password != "") {
		return c, errors.New("the Cassandra credentials require cassandras verified TLS")
	}
	c.timeout = cmp.Or(db.ConnectTimeout, defaultConnectTimeout)
	c.connections = orInt(db.MaxOpenConns, defaultMaxOpenConns)
	return c, nil
}

func validNativeTCPHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsUnspecified() && !ip.IsMulticast()
	}
	if len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if c != '-' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
				return false
			}
		}
	}
	return true
}

func cassandraSeeds(ctx context.Context, host string) ([]string, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []string{ip.String()}, nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 || len(ips) > 64 {
		return nil, errCassandraConnect
	}
	seeds := make([]string, 0, len(ips))
	for _, ip := range ips {
		if ip.Zone != "" || ip.IP.IsUnspecified() || ip.IP.IsMulticast() {
			return nil, errCassandraConnect
		}
		seeds = append(seeds, ip.IP.String())
	}
	return seeds, nil
}

func cassandraCluster(c cassandraConnection, seeds []string, dialer gocql.HostDialer) *gocql.ClusterConfig {
	cfg := gocql.NewCluster(seeds...)
	cfg.Port, cfg.Keyspace, cfg.NumConns, cfg.ProtoVersion = c.port, c.keyspace, c.connections, 4
	cfg.ConnectTimeout, cfg.Timeout, cfg.MaxWaitSchemaAgreement = c.timeout, c.timeout, c.timeout
	cfg.HostDialer = dialer
	cfg.Logger = gocql.NewLogger(gocql.LogLevelNone)
	cfg.RetryPolicy = &gocql.SimpleRetryPolicy{NumRetries: 0}
	// This driver counts the initial connection attempt in MaxRetries.
	// Zero skips dialing and dereferences a nil connection in its pool.
	cfg.ReconnectionPolicy = &gocql.ConstantReconnectionPolicy{MaxRetries: 1}
	cfg.Metadata.CacheMode = gocql.KeyspaceOnly
	if c.user != "" {
		cfg.Authenticator = gocql.PasswordAuthenticator{Username: c.user, Password: c.password}
	}
	return cfg
}
