// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	mssql "github.com/microsoft/go-mssqldb" // registers "sqlserver"
	_ "modernc.org/sqlite"                  // registers "sqlite" (pure Go, no cgo)

	"github.com/go-gen-ecosystem/go-migrate/internal/dialect"
)

// Connection defaults.
const (
	defaultConnectTimeout = 10 * time.Second
	defaultMaxOpenConns   = 4
	defaultPostgresPort   = 5432
	defaultMySQLPort      = 3306
	defaultSQLServerPort  = 1433
	defaultHost           = "localhost"
	sqliteBusyTimeoutMS   = 10000
)

// driverNames maps a dialect to its registered database/sql driver.
var driverNames = map[string]string{
	dialect.MySQL:     "mysql",
	dialect.SQLite:    "sqlite",
	dialect.SQLServer: "sqlserver",
}

// Open resolves the dialect and DSN, opens the pool and verifies it with a
// bounded ping. Errors never contain the DSN, which usually holds a password.
func Open(ctx context.Context, db Database) (*sql.DB, string, error) {
	conn, name, _, err := open(ctx, db, false)
	return conn, name, err
}

// OpenWithEndpoint also returns the credential-free route used for approvals.
func OpenWithEndpoint(ctx context.Context, db Database) (*sql.DB, string, string, error) {
	return open(ctx, db, true)
}

func open(ctx context.Context, db Database, withEndpoint bool) (*sql.DB, string, string, error) {
	name, dsn, err := Resolve(db)
	if err != nil {
		return nil, "", "", err
	}
	if sqlcipherSelected(db) {
		return openSQLCipher(ctx, db, dsn)
	}
	poolName := name
	if name == dialect.SQLite && sqliteCGOSelected(db) {
		poolName = SQLiteCGODriver
	}
	conn, endpoint, err := preparePool(poolName, dsn, withEndpoint)
	if err != nil {
		return nil, "", "", err
	}
	maxOpen := db.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = defaultMaxOpenConns
	}
	if name == dialect.SQLite && strings.Contains(dsn, ":memory:") {
		maxOpen = 1 // each connection to :memory: is a different database
	}
	conn.SetMaxOpenConns(maxOpen)
	conn.SetMaxIdleConns(maxOpen)

	timeout := db.ConnectTimeout
	if timeout <= 0 {
		timeout = defaultConnectTimeout
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := conn.PingContext(pctx); err != nil {
		_ = conn.Close()
		if poolName == SQLiteCGODriver {
			return nil, "", "", sqliteCGOConnectError(pctx, err)
		}
		return nil, "", "", connectError(pctx, db, name, err)
	}
	return conn, name, endpoint, nil
}

func preparePool(name, dsn string, withEndpoint bool) (*sql.DB, string, error) {
	if name == dialect.Postgres {
		return openPostgresPool(dsn, withEndpoint)
	}
	var endpoint string
	if withEndpoint {
		var err error
		endpoint, err = approvalEndpoint(name, dsn)
		if err != nil {
			return nil, "", err
		}
	}
	conn, err := openPool(name, dsn)
	if err == nil {
		return conn, endpoint, nil
	}
	switch name {
	case dialect.SQLServer:
		return nil, "", errors.New("invalid SQL Server connection configuration")
	case dialect.Oracle:
		return nil, "", errors.New("invalid Oracle connection configuration")
	case dialect.DB2:
		return nil, "", errors.New("invalid Db2 connection configuration")
	default:
		return nil, "", fmt.Errorf("open %s database: %w", name, err)
	}
}

func connectError(ctx context.Context, db Database, name string, err error) error {
	switch name {
	case dialect.Postgres:
		return postgresConnectError(ctx, err)
	case dialect.SQLServer:
		return sqlServerConnectError(ctx, err)
	case dialect.Oracle:
		return oracleConnectError(ctx, err)
	case dialect.DB2:
		return db2ConnectError(ctx, err)
	default:
		return fmt.Errorf("connect to %s database: %w", name, scrub(err, db.Password))
	}
}

func openPool(name, dsn string) (*sql.DB, error) {
	switch name {
	case SQLiteCGODriver:
		return openSQLiteCGOPool(dsn)
	case dialect.Oracle:
		return openOraclePool(dsn)
	case dialect.DB2:
		return openDB2Pool(dsn)
	default:
		return sql.Open(driverNames[name], dsn)
	}
}

// Resolve returns the dialect name and driver DSN for db. The driver is
// taken from db.Driver or inferred from the DSN (postgres://, mysql://,
// sqlserver://, oracle://, db2://, sqlite://, file:, *.db).
func Resolve(db Database) (string, string, error) {
	if strings.EqualFold(db.Driver, ClickHouseCloudDriver) || strings.HasPrefix(db.DSN, "clickhouse:") && (strings.Contains(db.DSN, "gomigrate_service=") || strings.Contains(db.DSN, "gomigrate_generation=")) {
		return "", "", ErrClickHouseCloudConfig
	}
	if qlSelected(db) {
		return "", "", ErrQLConfig
	}
	if sqlcipherSelected(db) {
		path, err := sqlcipherPath(db)
		if err != nil {
			return "", "", err
		}
		return dialect.SQLite, path, nil
	}
	if strings.EqualFold(strings.TrimSpace(db.Driver), RQLiteDriver) || inferDriver(db.DSN) == RQLiteDriver {
		return "", "", ErrRQLiteConfig
	}
	if spannerSelected(db.Driver, db.DSN) {
		return "", "", ErrSpannerConfig
	}
	if strings.EqualFold(strings.TrimSpace(db.Driver), ScyllaDBDriver) || inferDriver(db.DSN) == ScyllaDBDriver {
		return "", "", ErrScyllaDBConfig
	}
	if firebirdSelected(db.Driver, db.DSN) {
		return "", "", ErrFirebirdConfig
	}
	for _, driver := range []string{db.Driver, inferDriver(db.DSN)} {
		if profile := pgWireProfile(driver); profile != nil {
			return "", "", profile.invalid
		}
	}
	d, err := resolveDialect(db)
	if err != nil {
		return "", "", err
	}
	var dsn string
	switch d.Name() {
	case dialect.Postgres:
		dsn, err = postgresDSN(db)
	case dialect.MySQL:
		dsn, err = mysqlDSN(db)
	case dialect.SQLServer:
		dsn, err = sqlServerDSN(db)
	case dialect.Oracle:
		dsn, err = oracleDSN(db)
	case dialect.DB2:
		dsn, err = db2DSN(db)
	default:
		if sqliteCGOSelected(db) {
			dsn, err = sqliteCGODSN(db)
		} else {
			dsn, err = sqliteDSN(db)
		}
	}
	return d.Name(), dsn, err
}

var errCannotInferDriver = errors.New("cannot infer the database driver: set database.driver or --driver (postgres, mysql, sqlite, sqlserver, oracle, db2)")

func resolveDialect(db Database) (*dialect.Dialect, error) {
	driver := db.Driver
	if driver == "" {
		driver = inferDriver(db.DSN)
	}
	if driver == "" {
		if db.DSN == "" && db.Name == "" {
			return nil, ErrNoDatabase
		}
		return nil, errCannotInferDriver
	}
	return dialect.Lookup(driver)
}

// MongoDBDriver identifies native MongoDB command catalogs in configuration.
const MongoDBDriver = "mongodb"

// ClickHouseDriver selects the self-managed ClickHouse profile.
const ClickHouseDriver = "clickhouse"

// ClickHouseCloudDriver selects the dedicated verified-TLS managed profile.
const ClickHouseCloudDriver = "clickhouse-cloud"

// Neo4jDriver selects a native Cypher migration catalog.
const Neo4jDriver = "neo4j"

// CassandraDriver selects native Cassandra CQL catalogs and connections.
const CassandraDriver = "cassandra"

func inferDriver(dsn string) string {
	lower := strings.ToLower(dsn)
	if scheme, _, ok := strings.Cut(lower, "://"); ok {
		if isNeo4jScheme(scheme) {
			return Neo4jDriver
		}
	}
	switch {
	case strings.HasPrefix(lower, "ql:"), strings.HasPrefix(lower, "ql2:"), strings.HasPrefix(lower, "ql-mem:"):
		return QLDriver
	case strings.HasPrefix(lower, "sqlcipher:"):
		return SQLCipherDriver
	case strings.HasPrefix(lower, "spanner://"):
		return SpannerDriver
	case strings.HasPrefix(lower, "yugabytedb://"):
		return YugabyteDBDriver
	case strings.HasPrefix(lower, "cockroachdb://"):
		return CockroachDBDriver
	case strings.HasPrefix(lower, "cratedb://"):
		return CrateDBDriver
	case strings.HasPrefix(lower, "rqlite://"):
		return RQLiteDriver
	case strings.HasPrefix(lower, "redshift://"):
		return RedshiftDriver
	case strings.HasPrefix(lower, "firebird://"):
		return FirebirdDriver
	case strings.HasPrefix(lower, "cassandra://"), strings.HasPrefix(lower, "cassandras://"):
		return CassandraDriver
	case strings.HasPrefix(lower, "scylladb://"), strings.HasPrefix(lower, "scylladbs://"):
		return ScyllaDBDriver
	case strings.HasPrefix(lower, "clickhouse://"):
		return ClickHouseDriver
	case strings.HasPrefix(lower, "mongodb://"), strings.HasPrefix(lower, "mongodb+srv://"):
		return MongoDBDriver
	case strings.HasPrefix(lower, "postgres://"), strings.HasPrefix(lower, "postgresql://"):
		return dialect.Postgres
	case strings.HasPrefix(lower, "mysql://"):
		return dialect.MySQL
	case strings.HasPrefix(lower, "sqlserver://"):
		return dialect.SQLServer
	case strings.HasPrefix(lower, "oracle://"):
		return dialect.Oracle
	case strings.HasPrefix(lower, "db2://"), strings.HasPrefix(lower, "db2s://"):
		return dialect.DB2
	case strings.HasPrefix(lower, "sqlite://"), strings.HasPrefix(lower, "sqlite3://"), strings.HasPrefix(lower, "file:"),
		strings.HasSuffix(lower, ".db"), strings.HasSuffix(lower, ".sqlite"), strings.HasSuffix(lower, ".sqlite3"),
		lower == ":memory:":
		return dialect.SQLite
	}
	return ""
}

func sqlServerDSN(db Database) (string, error) {
	if db.SSLMode != "" {
		return "", errors.New("set SQL Server TLS options in the sqlserver:// URL or database.params")
	}
	u := &url.URL{Scheme: "sqlserver"}
	if db.DSN != "" {
		parsed, err := url.Parse(db.DSN)
		if err != nil || !strings.EqualFold(parsed.Scheme, "sqlserver") || parsed.Hostname() == "" || parsed.Fragment != "" {
			return "", errors.New("invalid sqlserver:// URL")
		}
		u = parsed
		u.Scheme = "sqlserver"
	} else {
		if db.Name == "" {
			return "", ErrNoDatabase
		}
		u.Host = net.JoinHostPort(or(db.Host, defaultHost), strconv.Itoa(orInt(db.Port, defaultSQLServerPort)))
		if db.User != "" {
			u.User = url.UserPassword(db.User, db.Password)
		}
	}
	params, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", errors.New("invalid sqlserver:// URL parameters")
	}
	q := url.Values{"encrypt": {"true"}, "trustservercertificate": {"false"}}
	if db.Name != "" && db.DSN == "" {
		q.Set("database", db.Name)
	}
	if err := mergeSQLServerParams(q, db.Params, params); err != nil {
		return "", err
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func mergeSQLServerParams(q url.Values, config map[string]string, dsn url.Values) error {
	seen := make(map[string]bool, len(config)+len(dsn))
	for k, values := range dsn {
		k = strings.ToLower(k)
		if len(values) != 1 || seen[k] {
			return errors.New("duplicate SQL Server URL parameter")
		}
		seen[k] = true
		q.Set(k, values[0])
	}
	configured := make(map[string]bool, len(config))
	for k, value := range config {
		k = strings.ToLower(k)
		if configured[k] {
			return errors.New("duplicate SQL Server configuration parameter")
		}
		configured[k] = true
		if !seen[k] {
			q.Set(k, value)
		}
	}
	return nil
}

func sqlServerConnectError(ctx context.Context, err error) error {
	if cause := ctx.Err(); cause != nil {
		return fmt.Errorf("connect to SQL Server: %w", cause)
	}
	var serverError mssql.Error
	if errors.As(err, &serverError) {
		return fmt.Errorf("connect to SQL Server: server error %d", serverError.Number)
	}
	// Never include a driver diagnostic containing user information, startup
	// parameters, or a URL whose query string may carry additional credentials.
	return errors.New("connect to SQL Server: check server address, database, credentials, and TLS settings")
}

func postgresDSN(db Database) (string, error) {
	if db.DSN != "" {
		return mergePostgresParams(db)
	}
	if db.Name == "" {
		return "", ErrNoDatabase
	}
	u := url.URL{
		Scheme: "postgres",
		Host:   net.JoinHostPort(or(db.Host, defaultHost), strconv.Itoa(orInt(db.Port, defaultPostgresPort))),
		Path:   "/" + db.Name,
	}
	if db.User != "" {
		u.User = url.UserPassword(db.User, db.Password)
	}
	q := url.Values{}
	for k, v := range db.Params {
		q.Set(k, v)
	}
	if db.SSLMode != "" {
		q.Set("sslmode", db.SSLMode)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// mysqlDSN accepts a go-sql-driver DSN, a mysql:// URL, or fields, and always
// sets parseTime=true and UTC so the history table's timestamps scan.
func mysqlDSN(db Database) (string, error) {
	dsn := db.DSN
	var rawQuery string
	switch {
	case strings.HasPrefix(strings.ToLower(dsn), "mysql://"):
		u, err := url.Parse(dsn)
		if err != nil {
			return "", errors.New("invalid mysql:// URL")
		}
		mc := mysqldriver.NewConfig()
		mc.Net, mc.Addr, mc.DBName = "tcp", u.Host, strings.TrimPrefix(u.Path, "/")
		if u.Port() == "" {
			mc.Addr = net.JoinHostPort(u.Hostname(), strconv.Itoa(defaultMySQLPort))
		}
		if u.User != nil {
			mc.User = u.User.Username()
			mc.Passwd, _ = u.User.Password()
		}
		dsn = mc.FormatDSN()
		rawQuery = u.RawQuery
	case dsn != "":
		// Like the driver, locate the database after the last slash. A
		// question mark in a native DSN password belongs to the password.
		start := strings.LastIndexByte(dsn, '/') + 1
		database, raw, _ := strings.Cut(dsn[start:], "?")
		dsn = dsn[:start] + database
		rawQuery = raw
	default:
		if db.Name == "" {
			return "", ErrNoDatabase
		}
		mc := mysqldriver.NewConfig()
		mc.Net = "tcp"
		mc.Addr = net.JoinHostPort(or(db.Host, defaultHost), strconv.Itoa(orInt(db.Port, defaultMySQLPort)))
		mc.User, mc.Passwd, mc.DBName = db.User, db.Password, db.Name
		dsn = mc.FormatDSN()
	}
	params, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", errors.New("invalid mysql DSN parameters")
	}
	for k, v := range db.Params {
		if !params.Has(k) {
			params.Set(k, v)
		}
	}
	params.Set("parseTime", "true")
	params.Del("loc") // The driver's default is UTC.
	mc, err := mysqldriver.ParseDSN(dsn + "?" + params.Encode())
	if err != nil {
		return "", errors.New("invalid mysql DSN")
	}
	return mc.FormatDSN(), nil
}

// sqliteDSN builds a modernc.org/sqlite DSN with a busy timeout and
// immediate write transactions, so concurrent writers wait instead of
// failing with SQLITE_BUSY.
func sqliteDSN(db Database) (string, error) {
	dsn := db.DSN
	if dsn == "" {
		dsn = db.Name
	}
	for _, p := range []string{"sqlite://", "sqlite3://"} {
		if len(dsn) >= len(p) && strings.EqualFold(dsn[:len(p)], p) {
			dsn = dsn[len(p):]
		}
	}
	if dsn == "" {
		return "", ErrNoDatabase
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	if !strings.Contains(dsn, "busy_timeout") {
		dsn += sep + "_pragma=busy_timeout(" + strconv.Itoa(sqliteBusyTimeoutMS) + ")"
		sep = "&"
	}
	if !strings.Contains(dsn, "_txlock") {
		dsn += sep + "_txlock=immediate"
	}
	return dsn, nil
}

// scrub removes a password from a driver error message, defensively.
func scrub(err error, password string) error {
	if password == "" || !strings.Contains(err.Error(), password) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), password, "****"))
}

func or(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

func orInt(v, fallback int) int {
	if v > 0 {
		return v
	}
	return fallback
}

// mergePostgresParams adds params/sslmode from the config to an explicit DSN
// (URL or keyword form) without overriding values the DSN already sets.
func mergePostgresParams(db Database) (string, error) {
	extra := map[string]string{}
	for k, v := range db.Params {
		extra[k] = v
	}
	if db.SSLMode != "" {
		extra["sslmode"] = db.SSLMode
	}
	if len(extra) == 0 {
		return db.DSN, nil
	}
	if strings.Contains(db.DSN, "://") {
		u, err := url.Parse(db.DSN)
		if err != nil {
			return "", errInvalidPostgresConfig
		}
		q := u.Query()
		for k, v := range extra {
			if !q.Has(k) {
				q.Set(k, v)
			}
		}
		u.RawQuery = q.Encode()
		return u.String(), nil
	}
	dsn := db.DSN
	for k, v := range extra {
		if !strings.Contains(dsn, k+"=") {
			dsn += " " + k + "=" + v
		}
	}
	return dsn, nil
}
