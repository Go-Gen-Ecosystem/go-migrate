// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"crypto/tls"
	"net"
	"strconv"
	"sync"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

// gocql v2.1.2 creates its own startup context. Track raw connections until
// CreateSession returns so cancellation also interrupts protocol/auth reads,
// not just dialing. Successful sessions stop observing the caller's context.
type cassandraDialer struct {
	mu               sync.Mutex
	starting, failed bool
	startup          context.Context
	cancel           context.CancelFunc
	connections      map[net.Conn]struct{}
	dial             net.Dialer
	tls              *tls.Config
	seedName         string
	seedEndpoints    map[string]bool
}

func newCassandraDialer(c cassandraConnection, seeds []string) *cassandraDialer {
	ctx, cancel := context.WithCancel(context.Background())
	d := &cassandraDialer{
		starting: true, startup: ctx, cancel: cancel,
		connections: make(map[net.Conn]struct{}),
		dial:        net.Dialer{Timeout: c.timeout, KeepAlive: 30 * time.Second},
		seedName:    c.host, seedEndpoints: make(map[string]bool, len(seeds)),
	}
	if c.tls {
		d.tls = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	for _, ip := range seeds {
		d.seedEndpoints[net.JoinHostPort(ip, strconv.Itoa(c.port))] = true
	}
	return d
}

func (d *cassandraDialer) DialHost(ctx context.Context, host *gocql.HostInfo) (*gocql.DialedHost, error) {
	d.mu.Lock()
	starting, failed := d.starting, d.failed
	d.mu.Unlock()
	if failed {
		return nil, errCassandraConnect
	}
	ctx, cancel := context.WithTimeout(ctx, d.dial.Timeout)
	defer cancel()
	if starting {
		stop := context.AfterFunc(d.startup, cancel)
		defer stop()
	}
	conn, err := d.dial.DialContext(ctx, "tcp", host.ConnectAddressAndPort())
	if err != nil {
		return nil, err
	}
	tracked := &cassandraTrackedConn{Conn: conn, owner: d}
	d.mu.Lock()
	if d.failed {
		d.mu.Unlock()
		_ = conn.Close()
		return nil, errCassandraConnect
	}
	if d.starting {
		d.connections[conn] = struct{}{}
	}
	d.mu.Unlock()
	if d.tls == nil {
		return &gocql.DialedHost{Conn: tracked, DisableCoalesce: true}, nil
	}
	cfg := d.tls.Clone()
	cfg.ServerName = host.ConnectAddress().String()
	if d.seedEndpoints[host.ConnectAddressAndPort()] {
		cfg.ServerName = d.seedName
	}
	secured := tls.Client(tracked, cfg)
	if err := secured.HandshakeContext(ctx); err != nil {
		_ = tracked.Close()
		return nil, err
	}
	return &gocql.DialedHost{Conn: secured, DisableCoalesce: true}, nil
}

func (d *cassandraDialer) abort() {
	d.mu.Lock()
	if !d.starting {
		d.mu.Unlock()
		return
	}
	d.failed = true
	d.cancel()
	connections := d.connections
	d.connections = nil
	d.mu.Unlock()
	for conn := range connections {
		_ = conn.Close()
	}
}

func (d *cassandraDialer) detach(ctx context.Context) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failed || cassandraStartupError(ctx) != nil {
		return false
	}
	d.starting = false
	d.connections = nil
	return true
}

type cassandraTrackedConn struct {
	net.Conn
	owner *cassandraDialer
}

func (c *cassandraTrackedConn) Close() error {
	c.owner.mu.Lock()
	delete(c.owner.connections, c.Conn)
	c.owner.mu.Unlock()
	return c.Conn.Close()
}
