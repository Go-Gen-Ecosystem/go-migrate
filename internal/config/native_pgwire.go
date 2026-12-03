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
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-gen-ecosystem/go-migrate/internal/pgwirename"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// CockroachDBDriver selects the native CockroachDB migration runner.
const CockroachDBDriver = "cockroachdb"

// ErrCockroachDBConfig identifies invalid native settings without exposing
// credentials, certificate filenames or arbitrary URI parameters.
var ErrCockroachDBConfig = errors.New("invalid CockroachDB connection configuration; use a URI with an explicit database, gomigrate_schema and verified TLS")

var errCockroachDBConnect = errors.New("cannot connect to CockroachDB; check the server, database, credentials and verified TLS settings")

// YugabyteDBDriver selects the native YSQL table runner.
const YugabyteDBDriver = "yugabytedb"

// ErrYugabyteDBConfig redacts URI credentials and TLS filenames.
var ErrYugabyteDBConfig = errors.New("invalid YugabyteDB connection configuration; use a URI with an explicit database, gomigrate_schema and verified TLS")

// CrateDBDriver selects the native CrateDB table runner.
const CrateDBDriver = "cratedb"

// ErrCrateDBConfig redacts URI credentials and TLS filenames.
var ErrCrateDBConfig = errors.New("invalid CrateDB connection configuration; use a URI with an explicit database, gomigrate_schema and verified TLS")

type nativePGWireProfile struct {
	driver, defaultPort string
	invalid, connect    error
	validSchema         func(string) bool
	privateParameters   []string
	validateTarget      func(nativePGWireTarget) bool
}

var cockroachProfile = nativePGWireProfile{driver: CockroachDBDriver, defaultPort: "26257", invalid: ErrCockroachDBConfig, connect: errCockroachDBConnect, validSchema: pgwirename.ValidCockroachSchema}
var yugabyteProfile = nativePGWireProfile{driver: YugabyteDBDriver, defaultPort: "5433", invalid: ErrYugabyteDBConfig, connect: errors.New("cannot connect to YugabyteDB; check the server, database, credentials and verified TLS settings"), validSchema: pgwirename.ValidYugabyteSchema}
var crateProfile = nativePGWireProfile{driver: CrateDBDriver, defaultPort: "5432", invalid: ErrCrateDBConfig, connect: errors.New("cannot connect to CrateDB; check the server, database, credentials and verified TLS settings"), validSchema: pgwirename.ValidCrateDBSchema}

func pgWireProfile(driver string) *nativePGWireProfile {
	switch strings.ToLower(strings.TrimSpace(driver)) {
	case CockroachDBDriver:
		return &cockroachProfile
	case YugabyteDBDriver:
		return &yugabyteProfile
	case CrateDBDriver:
		return &crateProfile
	case RedshiftDriver:
		return &redshiftProfile
	default:
		return nil
	}
}

func (p *nativePGWireProfile) acceptsScheme(scheme string) bool {
	return scheme == p.driver || scheme == "postgres" || scheme == "postgresql"
}

type nativePGWireTarget struct {
	profile                      *nativePGWireProfile
	host, port, database, schema string
	user, password               string
	tls                          url.Values
	parameters                   url.Values
}

// OpenCockroachDB opens and pings a caller-owned pool. The URI alone selects
// host, database, schema and TLS; gomigrate_schema is removed before pgx sees it.
// Credentials may come from the URI or YAML. With no username, pgx's PGUSER/OS
// default applies; ambient passwords, passfiles and TLS files do not.
// Plaintext requires an explicit IP loopback and no password. An explicit
// client certificate/key pair requires the server to use that certificate.
func OpenCockroachDB(ctx context.Context, db Database) (*sql.DB, string, error) {
	return cockroachProfile.open(ctx, db)
}

// OpenYugabyteDB opens a bounded, verified YSQL connection to an explicit schema.
func OpenYugabyteDB(ctx context.Context, db Database) (*sql.DB, string, error) {
	return yugabyteProfile.open(ctx, db)
}

// OpenCrateDB opens and pings a bounded PostgreSQL-wire pool for an explicit
// application schema. The URI database is a connection setting; CrateDB reports
// current_database() as "crate" independently. The native CrateDB runner must
// verify the actual engine, node identity and metadata visibility before use.
func OpenCrateDB(ctx context.Context, db Database) (*sql.DB, string, error) {
	return crateProfile.open(ctx, db)
}

func (p *nativePGWireProfile) open(ctx context.Context, db Database) (*sql.DB, string, error) {
	if ctx == nil {
		return nil, "", p.invalid
	}
	cfg, schema, err := p.config(db)
	if err != nil {
		return nil, "", err
	}
	pool, err := p.openConfig(ctx, db, cfg)
	if err != nil {
		return nil, "", err
	}
	return pool, schema, nil
}

func (p *nativePGWireProfile) openConfig(ctx context.Context, db Database, cfg *pgx.ConnConfig) (*sql.DB, error) {
	pool := sql.OpenDB(postgresConnector{stdlib.GetConnector(*cfg)})
	maxOpen := orInt(db.MaxOpenConns, defaultMaxOpenConns)
	pool.SetMaxOpenConns(maxOpen)
	pool.SetMaxIdleConns(maxOpen)
	pctx, cancel := context.WithTimeout(ctx, cmp.Or(db.ConnectTimeout, defaultConnectTimeout))
	defer cancel()
	if err := pool.PingContext(pctx); err != nil {
		_ = pool.Close()
		if errors.Is(err, context.Canceled) || errors.Is(pctx.Err(), context.Canceled) {
			return nil, errors.Join(p.connect, context.Canceled)
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(pctx.Err(), context.DeadlineExceeded) {
			return nil, errors.Join(p.connect, context.DeadlineExceeded)
		}
		return nil, p.connect
	}
	return pool, nil
}

func (p *nativePGWireProfile) config(db Database) (*pgx.ConnConfig, string, error) {
	target, err := p.parseTarget(db)
	if err != nil {
		return nil, "", err
	}
	cfg, err := target.pgxConfig(cmp.Or(db.ConnectTimeout, defaultConnectTimeout))
	return cfg, target.schema, err
}

func (p *nativePGWireProfile) parseTarget(db Database) (nativePGWireTarget, error) {
	target := nativePGWireTarget{profile: p}
	selected := strings.EqualFold(strings.TrimSpace(db.Driver), p.driver) || db.Driver == "" && inferDriver(db.DSN) == p.driver
	if !selected {
		return target, p.invalid
	}
	if db.Host != "" || db.Port != 0 || db.Name != "" || db.SSLMode != "" || db.Cluster != "" || len(db.Params) != 0 || db.ConnectTimeout < 0 || db.MaxOpenConns < 0 {
		return target, p.invalid
	}
	u, err := url.Parse(db.DSN)
	if err != nil || !p.acceptsScheme(u.Scheme) || u.Opaque != "" || strings.Contains(db.DSN, "#") || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return target, p.invalid
	}
	if strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "[") || strings.HasPrefix(u.Host, "[") && net.ParseIP(u.Hostname()) == nil || !validNativeTCPHost(u.Hostname()) {
		return target, p.invalid
	}
	target.host, target.port, target.database = u.Hostname(), p.defaultPort, strings.TrimPrefix(u.Path, "/")
	if u.Port() != "" {
		n, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || n == 0 {
			return target, p.invalid
		}
		target.port = strconv.FormatUint(n, 10)
	}
	if target.database == "" || !utf8.ValidString(target.database) || strings.ContainsAny(target.database, `/\`) || strings.IndexFunc(target.database, unicode.IsControl) >= 0 || p.driver == CockroachDBDriver && strings.EqualFold(target.database, "system") {
		return target, p.invalid
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return target, p.invalid
	}
	for key, values := range q {
		if len(values) != 1 || values[0] == "" {
			return target, p.invalid
		}
		switch key {
		case "gomigrate_schema", "sslmode", "sslrootcert", "sslcert", "sslkey":
		default:
			if !slices.Contains(p.privateParameters, key) {
				return target, p.invalid
			}
		}
	}
	target.schema = q.Get("gomigrate_schema")
	if p.validSchema != nil && !p.validSchema(target.schema) {
		return target, p.invalid
	}
	q.Del("gomigrate_schema")
	target.parameters = make(url.Values, len(p.privateParameters))
	for _, key := range p.privateParameters {
		target.parameters.Set(key, q.Get(key))
		q.Del(key)
	}
	target.user, target.password = db.User, db.Password
	if u.User != nil {
		target.user = u.User.Username()
		target.password, _ = u.User.Password()
		if target.user == "" {
			return target, p.invalid
		}
	}
	if target.user == "" && target.password != "" || !utf8.ValidString(target.user) || !utf8.ValidString(target.password) || strings.ContainsRune(target.user, 0) || strings.ContainsRune(target.password, 0) {
		return target, p.invalid
	}
	target.tls = q
	if err := target.validateTLS(); err != nil {
		return target, err
	}
	if p.validateTarget != nil && !p.validateTarget(target) {
		return target, p.invalid
	}
	return target, nil
}

func (target nativePGWireTarget) validateTLS() error {
	mode := target.tls.Get("sslmode")
	if mode == "" {
		mode = "verify-full"
		target.tls.Set("sslmode", mode)
	}
	if mode != "verify-full" && mode != "disable" {
		return target.profile.invalid
	}
	if (target.tls.Get("sslcert") == "") != (target.tls.Get("sslkey") == "") {
		return target.profile.invalid
	}
	if mode == "disable" {
		ip := net.ParseIP(target.host)
		if ip == nil || !ip.IsLoopback() || target.password != "" || target.tls.Get("sslcert") != "" || target.tls.Get("sslkey") != "" || target.tls.Get("sslrootcert") != "" {
			return target.profile.invalid
		}
	}
	return nil
}

func (target nativePGWireTarget) pgxConfig(timeout time.Duration) (*pgx.ConnConfig, error) {
	// pgx applies service settings before constructing TLS. Refuse this extra
	// target source without mutating the process environment or opening it.
	if os.Getenv("PGSERVICE") != "" || os.Getenv("PGSERVICEFILE") != "" {
		return nil, target.profile.invalid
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
	q.Set("target_session_attrs", "any") // one explicit route, no role fallback
	u.RawQuery = q.Encode()
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil {
		return nil, target.profile.invalid
	}
	if cfg.Host != target.host || strconv.Itoa(int(cfg.Port)) != target.port || cfg.Database != target.database || len(cfg.Fallbacks) != 0 {
		return nil, target.profile.invalid
	}
	if q.Get("sslmode") == "verify-full" && (cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != target.host) {
		return nil, target.profile.invalid
	}
	if q.Get("sslmode") == "disable" && cfg.TLSConfig != nil {
		return nil, target.profile.invalid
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
