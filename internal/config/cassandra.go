// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

var (
	errCassandraURI     = errors.New("invalid Cassandra connection URI")
	errCassandraConnect = errors.New("cannot connect to Cassandra")
)

// ErrCassandraConfig identifies invalid Cassandra connection settings. It
// excludes transport, authentication and server failures.
var ErrCassandraConfig = errors.New("invalid Cassandra connection configuration")

type cassandraConnection = cqlConnection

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
	return openCQLConnection(ctx, c, cassandraProfile)
}

var cassandraProfile = cqlProfile{driver: CassandraDriver, label: "Cassandra", plain: "cassandra", secure: "cassandras", uriError: errCassandraURI, configError: ErrCassandraConfig, connectError: errCassandraConnect}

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
	return parseCQLConnection(db, cassandraProfile)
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
