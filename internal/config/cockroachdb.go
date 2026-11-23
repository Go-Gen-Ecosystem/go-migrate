// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"cmp"
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-gen-ecosystem/go-migrate/internal/cockroachname"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// CockroachDBDriver selects the native CockroachDB migration runner.
const CockroachDBDriver = "cockroachdb"

// ErrCockroachDBConfig identifies invalid native settings without exposing
// credentials, certificate filenames or arbitrary URI parameters.
var ErrCockroachDBConfig = errors.New("invalid CockroachDB connection configuration; use a URI with an explicit database, gomigrate_schema and verified TLS")

var errCockroachDBConnect = errors.New("cannot connect to CockroachDB; check the server, database, credentials and verified TLS settings")

func cockroachDBSelected(driver, dsn string) bool {
	return strings.EqualFold(strings.TrimSpace(driver), CockroachDBDriver) || inferDriver(dsn) == CockroachDBDriver
}

type cockroachDBTarget struct {
	host, port, database, schema string
	user, password               string
	tls                          url.Values
}

// OpenCockroachDB opens and pings a caller-owned pool. The URI alone selects
// host, database, schema and TLS; gomigrate_schema is removed before pgx sees it.
// Credentials may come from the URI or YAML. With no username, pgx's PGUSER/OS
// default applies; ambient passwords, passfiles and TLS files do not.
// Plaintext requires an explicit IP loopback and no password. An explicit
// client certificate/key pair requires the server to use that certificate.
func OpenCockroachDB(ctx context.Context, db Database) (*sql.DB, string, error) {
	if ctx == nil {
		return nil, "", ErrCockroachDBConfig
	}
	cfg, schema, err := cockroachDBConfig(db)
	if err != nil {
		return nil, "", err
	}
	pool := sql.OpenDB(postgresConnector{stdlib.GetConnector(*cfg)})
	maxOpen := orInt(db.MaxOpenConns, defaultMaxOpenConns)
	pool.SetMaxOpenConns(maxOpen)
	pool.SetMaxIdleConns(maxOpen)
	pctx, cancel := context.WithTimeout(ctx, cmp.Or(db.ConnectTimeout, defaultConnectTimeout))
	defer cancel()
	if err := pool.PingContext(pctx); err != nil {
		_ = pool.Close()
		if errors.Is(err, context.Canceled) || errors.Is(pctx.Err(), context.Canceled) {
			return nil, "", errors.Join(errCockroachDBConnect, context.Canceled)
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(pctx.Err(), context.DeadlineExceeded) {
			return nil, "", errors.Join(errCockroachDBConnect, context.DeadlineExceeded)
		}
		return nil, "", errCockroachDBConnect
	}
	return pool, schema, nil
}

func cockroachDBConfig(db Database) (*pgx.ConnConfig, string, error) {
	target, err := parseCockroachDBTarget(db)
	if err != nil {
		return nil, "", err
	}
	cfg, err := target.pgxConfig(cmp.Or(db.ConnectTimeout, defaultConnectTimeout))
	return cfg, target.schema, err
}

func parseCockroachDBTarget(db Database) (cockroachDBTarget, error) {
	var target cockroachDBTarget
	selected := strings.EqualFold(strings.TrimSpace(db.Driver), CockroachDBDriver) || db.Driver == "" && inferDriver(db.DSN) == CockroachDBDriver
	if !selected {
		return target, ErrCockroachDBConfig
	}
	if db.Host != "" || db.Port != 0 || db.Name != "" || db.SSLMode != "" || db.Cluster != "" || len(db.Params) != 0 || db.ConnectTimeout < 0 || db.MaxOpenConns < 0 {
		return target, ErrCockroachDBConfig
	}
	u, err := url.Parse(db.DSN)
	if err != nil || (u.Scheme != "cockroachdb" && u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Opaque != "" || strings.Contains(db.DSN, "#") || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return target, ErrCockroachDBConfig
	}
	if strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "[") || strings.HasPrefix(u.Host, "[") && net.ParseIP(u.Hostname()) == nil || !validNativeTCPHost(u.Hostname()) {
		return target, ErrCockroachDBConfig
	}
	target.host, target.port, target.database = u.Hostname(), "26257", strings.TrimPrefix(u.Path, "/")
	if u.Port() != "" {
		n, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || n == 0 {
			return target, ErrCockroachDBConfig
		}
		target.port = strconv.FormatUint(n, 10)
	}
	if target.database == "" || !utf8.ValidString(target.database) || strings.ContainsAny(target.database, `/\`) || strings.IndexFunc(target.database, unicode.IsControl) >= 0 || strings.EqualFold(target.database, "system") {
		return target, ErrCockroachDBConfig
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return target, ErrCockroachDBConfig
	}
	for key, values := range q {
		if len(values) != 1 || values[0] == "" {
			return target, ErrCockroachDBConfig
		}
		switch key {
		case "gomigrate_schema", "sslmode", "sslrootcert", "sslcert", "sslkey":
		default:
			return target, ErrCockroachDBConfig
		}
	}
	target.schema = q.Get("gomigrate_schema")
	if !cockroachname.ValidSchema(target.schema) {
		return target, ErrCockroachDBConfig
	}
	q.Del("gomigrate_schema")
	target.user, target.password = db.User, db.Password
	if u.User != nil {
		target.user = u.User.Username()
		target.password, _ = u.User.Password()
		if target.user == "" {
			return target, ErrCockroachDBConfig
		}
	}
	if target.user == "" && target.password != "" || !utf8.ValidString(target.user) || !utf8.ValidString(target.password) || strings.ContainsRune(target.user, 0) || strings.ContainsRune(target.password, 0) {
		return target, ErrCockroachDBConfig
	}
	target.tls = q
	if err := target.validateTLS(); err != nil {
		return target, err
	}
	return target, nil
}

func (target cockroachDBTarget) validateTLS() error {
	mode := target.tls.Get("sslmode")
	if mode == "" {
		mode = "verify-full"
		target.tls.Set("sslmode", mode)
	}
	if mode != "verify-full" && mode != "disable" {
		return ErrCockroachDBConfig
	}
	if (target.tls.Get("sslcert") == "") != (target.tls.Get("sslkey") == "") {
		return ErrCockroachDBConfig
	}
	if mode == "disable" {
		ip := net.ParseIP(target.host)
		if ip == nil || !ip.IsLoopback() || target.password != "" || target.tls.Get("sslcert") != "" || target.tls.Get("sslkey") != "" || target.tls.Get("sslrootcert") != "" {
			return ErrCockroachDBConfig
		}
	}
	return nil
}

func (target cockroachDBTarget) pgxConfig(timeout time.Duration) (*pgx.ConnConfig, error) {
	// pgx applies service settings before constructing TLS. Refuse this extra
	// target source without mutating the process environment or opening it.
	if os.Getenv("PGSERVICE") != "" || os.Getenv("PGSERVICEFILE") != "" {
		return nil, ErrCockroachDBConfig
	}
	u := &url.URL{Scheme: "postgresql", Host: net.JoinHostPort(target.host, target.port), Path: "/" + target.database}
	if target.user != "" {
		u.User = url.User(target.user)
	}
	q := target.tls
	q.Set("password", target.password)
	q.Set("passfile", "")
	if q.Get("sslmode") == "disable" {
		q.Set("sslrootcert", "")
	} else if q.Get("sslrootcert") == "" {
		q.Set("sslrootcert", "system")
	}
	if q.Get("sslcert") == "" {
		q.Set("sslcert", "")
		q.Set("sslkey", "")
		q.Set("sslcertmode", "disable")
	} else {
		q.Set("sslcertmode", "require")
	}
	q.Set("connect_timeout", "0")        // the selected CLI budget sets exact durations below
	q.Set("target_session_attrs", "any") // one explicit CockroachDB route, no role fallback
	u.RawQuery = q.Encode()
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil {
		return nil, ErrCockroachDBConfig
	}
	if cfg.Host != target.host || strconv.Itoa(int(cfg.Port)) != target.port || cfg.Database != target.database || len(cfg.Fallbacks) != 0 {
		return nil, ErrCockroachDBConfig
	}
	if q.Get("sslmode") == "verify-full" && (cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != target.host) {
		return nil, ErrCockroachDBConfig
	}
	if q.Get("sslmode") == "disable" && cfg.TLSConfig != nil {
		return nil, ErrCockroachDBConfig
	}
	if cfg.TLSConfig != nil {
		cfg.TLSConfig.MinVersion = tls.VersionTLS12
	}
	cfg.RuntimeParams = map[string]string{"application_name": "gomigrate"}
	cfg.Password = target.password
	cfg.ConnectTimeout = timeout
	cfg.DialFunc = (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext
	return cfg, nil
}
