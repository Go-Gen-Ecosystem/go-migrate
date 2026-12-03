// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"strings"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/go-gen-ecosystem/go-migrate/internal/clickhousecloudtarget"
)

// ErrClickHouseCloudConfig is deliberately independent of private URI contents.
var ErrClickHouseCloudConfig = errors.New("invalid ClickHouse Cloud configuration; require a single managed native endpoint, explicit credentials, database, gomigrate_service, gomigrate_generation and verified TLS")

func cloudOptions(db Database) (*chdriver.Options, clickhousecloudtarget.Target, error) {
	invalid := func() (*chdriver.Options, clickhousecloudtarget.Target, error) {
		return nil, clickhousecloudtarget.Target{}, ErrClickHouseCloudConfig
	}
	if !strings.EqualFold(db.Driver, ClickHouseCloudDriver) || db.Host != "" || db.Port != 0 || db.User != "" || db.Password != "" || db.SSLMode != "" || len(db.Params) != 0 || db.Cluster != "" || db.MaxOpenConns < 0 || db.ConnectTimeout < 0 {
		return invalid()
	}
	u, err := url.Parse(db.DSN)
	if err != nil || u.Scheme != "clickhouse" || u.User == nil || u.User.Username() == "" || u.Opaque != "" || u.Fragment != "" || strings.ContainsAny(u.Host, ",/\\") {
		return invalid()
	}
	password, ok := u.User.Password()
	if !ok || password == "" {
		return invalid()
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return invalid()
	}
	for key, values := range q {
		if len(values) != 1 {
			return invalid()
		}
		switch key {
		case "database", "gomigrate_service", "gomigrate_generation":
		case "secure":
			if values[0] != "true" {
				return invalid()
			}
		default:
			return invalid()
		}
	}
	database, err := ClickHouseDatabase(db.DSN, db.Name)
	if err != nil || database == "" {
		return invalid()
	}
	port := u.Port()
	if port == "" {
		port = "9440"
	}
	host := strings.ToLower(u.Hostname())
	target := clickhousecloudtarget.Target{Endpoint: net.JoinHostPort(host, port), ServiceID: q.Get("gomigrate_service"), Database: database, RestoreGeneration: q.Get("gomigrate_generation")}
	if clickhousecloudtarget.Validate(target) != nil {
		return invalid()
	}
	timeout := db.ConnectTimeout
	if timeout == 0 {
		timeout = defaultConnectTimeout
	}
	options := &chdriver.Options{Protocol: chdriver.Native, Addr: []string{target.Endpoint}, Auth: chdriver.Auth{Database: database, Username: u.User.Username(), Password: password}, TLS: &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}, DialTimeout: timeout, ReadTimeout: timeout, Logger: slog.New(slog.DiscardHandler)}
	return options, target, nil
}

// ParseClickHouseCloudTarget performs only pure configuration validation.
func ParseClickHouseCloudTarget(db Database) (clickhousecloudtarget.Target, error) {
	_, target, err := cloudOptions(db)
	return target, err
}

// OpenClickHouseCloud confines every connection to one verified native TLS
// endpoint. The runner separately proves managed database capabilities and UUID.
func OpenClickHouseCloud(ctx context.Context, db Database) (*sql.DB, clickhousecloudtarget.Target, error) {
	if ctx == nil {
		return nil, clickhousecloudtarget.Target{}, ErrClickHouseCloudConfig
	}
	options, target, err := cloudOptions(db)
	if err != nil {
		return nil, target, err
	}
	if err = ctx.Err(); err != nil {
		return nil, target, err
	}
	pool := chdriver.OpenDB(options)
	size := db.MaxOpenConns
	if size == 0 {
		size = defaultMaxOpenConns
	}
	pool.SetMaxOpenConns(size)
	pool.SetMaxIdleConns(size)
	bounded, cancel := context.WithTimeout(ctx, options.DialTimeout)
	defer cancel()
	if err = pool.PingContext(bounded); err != nil {
		_ = pool.Close()
		if bounded.Err() != nil {
			return nil, target, bounded.Err()
		}
		return nil, target, errors.New("cannot connect to ClickHouse Cloud; check credentials and verified TLS settings")
	}
	return pool, target, nil
}
