// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlname"
)

// A profile is explicit product selection. A compatible native protocol never
// permits another product's URI scheme or changes the selected runner.
type cqlProfile struct {
	driver, label, plain, secure        string
	uriError, configError, connectError error
}

func (p cqlProfile) scheme(s string) bool { return s == p.plain || s == p.secure }

type cqlConnection struct {
	host, keyspace, user, password string
	port                           int
	tls                            bool
	timeout                        time.Duration
	connections                    int
}

func openCQLConnection(ctx context.Context, c cqlConnection, profile cqlProfile) (*gocql.Session, string, error) {
	if ctx == nil {
		return nil, "", errors.Join(profile.configError, fmt.Errorf("a %s connection requires a context", profile.label))
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if err := cassandraStartupError(ctx); err != nil {
		return nil, "", errors.Join(profile.connectError, err)
	}
	seeds, err := cassandraSeeds(ctx, c.host)
	if err != nil {
		return nil, "", errors.Join(profile.connectError, cassandraStartupError(ctx))
	}
	dialer := newCassandraDialer(c, seeds)
	stop := context.AfterFunc(ctx, dialer.abort)
	cfg := cassandraCluster(c, seeds, dialer)
	session, err := cfg.CreateSession()
	if err != nil {
		cause := cassandraStartupError(ctx)
		stop()
		dialer.abort()
		return nil, "", errors.Join(profile.connectError, cause)
	}
	// Detach under the same lock used by the cancellation callback. A
	// canceled startup never returns a live, partially initialized pool.
	ready := dialer.detach(ctx)
	stop()
	if !ready {
		dialer.abort()
		session.Close()
		return nil, "", errors.Join(profile.connectError, cassandraStartupError(ctx))
	}
	return session, c.keyspace, nil
}

func parseCQLConnection(db Database, profile cqlProfile) (cqlConnection, error) {
	var c cqlConnection
	if !strings.EqualFold(db.Driver, profile.driver) || db.Host != "" || db.Port != 0 || db.SSLMode != "" || db.Cluster != "" || len(db.Params) != 0 {
		return c, fmt.Errorf("configure %s host and TLS in the connection URI; host, port, sslmode, cluster and params are not supported", profile.label)
	}
	if db.ConnectTimeout < 0 || db.MaxOpenConns < 0 {
		return c, fmt.Errorf("the %s connection timeout and pool size must be nonnegative", profile.label)
	}
	u, err := url.Parse(db.DSN)
	if err != nil || !profile.scheme(u.Scheme) || u.Opaque != "" || strings.Contains(db.DSN, "#") || u.RawQuery != "" || u.ForceQuery || u.Hostname() == "" {
		return c, profile.uriError
	}
	host := u.Hostname()
	if strings.HasSuffix(u.Host, ":") || strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "[") || strings.HasPrefix(u.Host, "[") && net.ParseIP(host) == nil || !validNativeTCPHost(host) {
		return c, profile.uriError
	}
	c.host, c.port, c.tls = host, 9042, u.Scheme == profile.secure
	if port := u.Port(); port != "" {
		p, err := strconv.ParseUint(port, 10, 16)
		if err != nil || p == 0 {
			return c, profile.uriError
		}
		c.port = int(p)
	}
	c.keyspace = strings.TrimPrefix(u.Path, "/")
	if c.keyspace == "" {
		c.keyspace = db.Name
	} else if db.Name != "" && db.Name != c.keyspace {
		return c, fmt.Errorf("the %s URI and database.name select different keyspaces", profile.label)
	}
	if !cqlname.ValidKeyspace(c.keyspace) {
		return c, fmt.Errorf("select an explicit %s application keyspace in the URI or database.name", profile.label)
	}
	c.user, c.password = db.User, db.Password
	if u.User != nil {
		c.user = u.User.Username()
		c.password, _ = u.User.Password()
		if c.user == "" {
			return c, fmt.Errorf("the %s URI credentials require a username", profile.label)
		}
	}
	if c.user == "" && c.password != "" || !utf8.ValidString(c.user) || !utf8.ValidString(c.password) || strings.ContainsRune(c.user, 0) || strings.ContainsRune(c.password, 0) {
		return c, fmt.Errorf("invalid %s credentials", profile.label)
	}
	if !c.tls && (u.User != nil || c.user != "" || c.password != "") {
		return c, fmt.Errorf("the %s credentials require %s verified TLS", profile.label, profile.secure)
	}
	c.timeout = cmp.Or(db.ConnectTimeout, defaultConnectTimeout)
	c.connections = orInt(db.MaxOpenConns, defaultMaxOpenConns)
	return c, nil
}
