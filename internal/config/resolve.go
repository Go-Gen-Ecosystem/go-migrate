// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"errors"
	"net/url"
	"strings"

	"github.com/go-gen-ecosystem/go-migrate/sqlcipher"
)

type lookupEnv = func(string) (string, bool)

// A recognized DSN can replace a driver only from a lower priority source.
type source uint8

const (
	fromYAML source = iota
	fromDatabaseURL
	fromEnv
	fromFlag
)

type setting struct {
	raw    string
	source source
}

func (s *setting) override(value string, source source) {
	if value != "" {
		*s = setting{raw: value, source: source}
	}
}

func (s setting) expand(lookup lookupEnv) (string, error) {
	if s.source != fromYAML {
		return s.raw, nil // environment and flag values are already literal
	}
	return ExpandEnv(s.raw, lookup)
}

func databaseSettings(db Database, o Overrides, explicit bool, lookup lookupEnv) (dsn, driver setting) {
	dsn.raw, driver.raw = db.DSN, db.Driver
	if !explicit {
		if v, ok := lookup(EnvDatabaseURL); ok {
			dsn.override(v, fromDatabaseURL)
		}
	}
	if v, ok := lookup(EnvDSN); ok {
		dsn.override(v, fromEnv)
	}
	if v, ok := lookup(EnvDriver); ok {
		driver.override(v, fromEnv)
	}
	dsn.override(o.DSN, fromFlag)
	driver.override(o.Driver, fromFlag)
	return dsn, driver
}

// nativeFixedTableCatalog identifies profiles whose fixed-table catalogs retain
// unsupported execution selectors for validation and use native URI fields.
func nativeFixedTableCatalog(driver string) bool {
	return strings.EqualFold(driver, QLDriver) || strings.EqualFold(driver, RQLiteDriver) || strings.EqualFold(driver, CassandraDriver) || strings.EqualFold(driver, ScyllaDBDriver) || pgWireProfile(driver) != nil || strings.EqualFold(driver, FirebirdDriver) || strings.EqualFold(driver, SpannerDriver)
}

func (cfg *Config) resolve(o Overrides, explicit bool, lookup lookupEnv, use Use) error {
	if err := cfg.Database.resolve(o, explicit, lookup, use); err != nil {
		return err
	}
	if use == ForDatabase {
		return nil
	}
	if use == ForLint && nativeFixedTableCatalog(cfg.Database.Driver) && o.BaselineOnMigrate != "" {
		// SQL lint does not apply execution baselines. Preserve this explicit
		// selector for native profiles so validation can reject it.
		cfg.Migrations.BaselineOnMigrate = o.BaselineOnMigrate
	}
	return cfg.Migrations.resolve(o, lookup, use)
}

func (db *Database) resolve(o Overrides, explicit bool, lookup lookupEnv, use Use) error {
	dsn, driver := databaseSettings(*db, o, explicit, lookup)
	if dsn.source > driver.source {
		// A higher-priority DSN is literal (an environment variable or flag).
		inferred := inferDriver(dsn.raw)
		// A shared URI scheme retains the selected native profile. A filename
		// override likewise retains an explicit embedded file driver.
		if inferred == ClickHouseDriver || inferred == "postgres" || inferred == "sqlite" {
			profile, _ := driver.expand(lookup)
			if inferred == "sqlite" {
				switch fileDriver := strings.ToLower(strings.TrimSpace(profile)); fileDriver {
				case SQLCipherDriver, QLDriver:
					inferred = fileDriver
				}
			}
			if inferred == ClickHouseDriver && strings.EqualFold(profile, ClickHouseCloudDriver) {
				inferred = ClickHouseCloudDriver
			}
			if pg := pgWireProfile(profile); inferred == "postgres" && pg != nil {
				inferred = pg.driver
			}
		}
		driver.override(inferred, dsn.source)
	}
	name, err := driver.expand(lookup)
	for _, native := range []string{CockroachDBDriver, YugabyteDBDriver, FirebirdDriver, SpannerDriver, CrateDBDriver, RQLiteDriver, SQLCipherDriver, QLDriver} {
		if strings.EqualFold(strings.TrimSpace(name), native) {
			name = native
			break
		}
	}
	if use == ForCreate {
		// Creation needs only the file format. An absent driver preserves the
		// SQL default. A literal URI scheme suffices without resolving a DSN.
		if name == "" {
			name = inferDriver(dsn.raw)
		}
		*db = Database{Driver: name}
		return nil
	}
	if err != nil {
		return err
	}
	if use == ForLint {
		if name == "" {
			name = dsn.lintDriver(lookup)
		}
		if name == "" {
			return errCannotInferDriver
		}
		offline := Database{Driver: name}
		if nativeFixedTableCatalog(name) {
			offline.Cluster = db.Cluster
		}
		if strings.EqualFold(name, ClickHouseDriver) || strings.EqualFold(name, ClickHouseCloudDriver) {
			// The source grammar can also be checked without a configured
			// database name. Never expand the connection URI for this check.
			offline.Name, err = dsn.clickHouseLintDatabase(db.Name, lookup)
			if err != nil {
				return err
			}
			offline.Cluster = db.Cluster
		}
		if err := offline.resolveCluster(o.Cluster, lookup); err != nil {
			return err
		}
		*db = offline
		return nil
	}
	if err := offlineConnectionError(name, dsn.raw); err != nil {
		return err
	}
	db.Driver = name
	db.DSN, err = dsn.expand(lookup)
	if err != nil {
		return err
	}
	if db.Driver == "" {
		db.Driver = inferDriver(db.DSN)
	}
	if qlSelected(*db) {
		if o.Cluster != "" {
			return ErrQLConfig
		}
		if db.DSN == "" {
			if err := expandString(&db.Name, "", lookup); err != nil {
				return err
			}
		}
		path, err := QLFilename(*db)
		if err != nil {
			return err
		}
		db.Driver, db.DSN, db.Name = QLDriver, path, ""
		return nil
	}
	if sqlcipherSelected(*db) {
		if o.Cluster != "" {
			return sqlcipher.ErrInvalidConfig
		}
		if db.DSN == "" {
			if err := expandString(&db.Name, "", lookup); err != nil {
				return err
			}
		}
		path, err := sqlcipherPath(*db)
		if err != nil {
			return err
		}
		key, _ := lookup(EnvSQLCipherKey)
		db.sqlcipherKey = func() string { return key }
		db.Driver, db.DSN, db.Name = SQLCipherDriver, path, ""
		return nil
	}
	// A native URI selects a specific execution contract. Reject conflicting
	// explicit drivers before opening the migration directory or a connection.
	if pg := pgWireProfile(inferDriver(db.DSN)); pg != nil && pgWireProfile(db.Driver) != pg {
		return pg.invalid
	}
	if inferDriver(db.DSN) == RQLiteDriver && db.Driver != RQLiteDriver {
		return ErrRQLiteConfig
	}
	if err := offlineConnectionError(db.Driver, db.DSN); err != nil {
		return err
	}
	if spannerSelected(db.Driver, db.DSN) {
		if o.Cluster != "" {
			return ErrSpannerConfig
		}
		db.spannerEndpoint, db.spannerEndpointSet = lookup(EnvSpannerEmulatorRESTEndpoint)
		legacy, _ := lookup("SPANNER_EMULATOR_HOST")
		db.spannerLegacyEmulator = legacy != ""
		_, _, err := spannerConnection(*db)
		return err
	}
	if strings.EqualFold(db.Driver, Neo4jDriver) || nativeFixedTableCatalog(db.Driver) {
		db.selectNativeURIFields(dsn.source)
	}
	if err := db.resolveCluster(o.Cluster, lookup); err != nil {
		return err
	}
	for _, field := range []*string{&db.Host, &db.Name, &db.User, &db.Password, &db.SSLMode} {
		if err := expandString(field, "", lookup); err != nil {
			return err
		}
	}
	return expandMap(&db.Params, nil, lookup)
}

// A URI's own credentials supersede YAML credentials. A higher-priority URI
// database path also supersedes YAML database.name without expanding it.
// bolt+unix uses its path for the socket, so database.name still applies.
func (db *Database) selectNativeURIFields(priority source) {
	u, err := url.Parse(db.DSN)
	if err != nil {
		return
	}
	pg := pgWireProfile(db.Driver)
	recognized := isNeo4jScheme(u.Scheme) || isCassandraScheme(u.Scheme) || isScyllaDBScheme(u.Scheme) || u.Scheme == "firebird" || pg != nil && pg.acceptsScheme(u.Scheme)
	if !recognized {
		return
	}
	if u.User != nil {
		db.User, db.Password = "", ""
	}
	if priority > fromYAML && u.Scheme != "bolt+unix" && u.Path != "" && u.Path != "/" {
		db.Name = ""
	}
}

func (db *Database) resolveCluster(flag string, lookup lookupEnv) error {
	if db.Driver == RQLiteDriver && (flag != "" || db.Cluster != "") {
		return ErrRQLiteConfig
	}
	if strings.EqualFold(db.Driver, SpannerDriver) && (flag != "" || db.Cluster != "") {
		return ErrSpannerConfig
	}
	if strings.EqualFold(db.Driver, ScyllaDBDriver) && (flag != "" || db.Cluster != "") {
		return errors.Join(ErrScyllaDBConfig, errors.New("the ScyllaDB CQL catalog does not accept a cluster selector"))
	}
	if strings.EqualFold(db.Driver, FirebirdDriver) && (flag != "" || db.Cluster != "") {
		return ErrFirebirdConfig
	}
	if pg := pgWireProfile(db.Driver); pg != nil && (flag != "" || db.Cluster != "") {
		return pg.invalid
	}
	if strings.EqualFold(db.Driver, CassandraDriver) && (flag != "" || db.Cluster != "") {
		return errors.New("the Cassandra CQL catalog does not accept a cluster selector")
	}
	if strings.EqualFold(db.Driver, Neo4jDriver) && (flag != "" || db.Cluster != "") {
		return errors.New("Neo4j selects its deployment through the connection URI and does not accept a cluster selector")
	}
	if strings.EqualFold(db.Driver, ClickHouseCloudDriver) && (flag != "" || db.Cluster != "") {
		return errors.New("the ClickHouse Cloud catalog does not accept a cluster selector")
	}
	if !strings.EqualFold(db.Driver, ClickHouseDriver) {
		if flag != "" {
			return errors.New("--cluster requires the ClickHouse driver")
		}
		db.Cluster = ""
		return nil
	}
	s := setting{raw: db.Cluster}
	if value, ok := lookup(EnvClickHouseCluster); ok {
		s.override(value, fromEnv)
	}
	s.override(flag, fromFlag)
	value, err := s.expand(lookup)
	db.Cluster = value
	return err
}

// lintDriver inspects a literal scheme without looking up credentials embedded
// in the DSN. Only try interpolation when the DSN has no literal scheme and
// is the sole source of the dialect.
func (s setting) lintDriver(lookup lookupEnv) string {
	if prefix, _, templated := strings.Cut(s.raw, "${"); s.source == fromYAML && templated {
		if strings.Contains(prefix, "://") || strings.HasPrefix(strings.ToLower(prefix), "file:") {
			return inferDriver(prefix)
		}
	}
	dsn, err := s.expand(lookup)
	if err != nil {
		return ""
	}
	return inferDriver(dsn)
}

func (m *Migrations) resolve(o Overrides, lookup lookupEnv, use Use) error {
	if err := expandString(&m.Dir, o.Dir, lookup); err != nil || use == ForCreate {
		return err
	}
	if err := expandString(&m.Table, o.Table, lookup); err != nil {
		return err
	}
	if use == ForConnection {
		if err := expandString(&m.BaselineOnMigrate, o.BaselineOnMigrate, lookup); err != nil {
			return err
		}
	}
	if err := expandList(&m.Contexts, o.Contexts, lookup); err != nil {
		return err
	}
	if err := expandList(&m.Labels, o.Labels, lookup); err != nil {
		return err
	}
	return expandMap(&m.Placeholders, o.Placeholders, lookup)
}

func expandString(dst *string, override string, lookup lookupEnv) error {
	if override != "" {
		*dst = override
		return nil
	}
	var err error
	*dst, err = ExpandEnv(*dst, lookup)
	return err
}

func expandList(dst *[]string, overrides []string, lookup lookupEnv) error {
	if len(overrides) > 0 {
		*dst = overrides
		return nil
	}
	for i := range *dst {
		if err := expandString(&(*dst)[i], "", lookup); err != nil {
			return err
		}
	}
	return nil
}

func expandMap(dst *map[string]string, overrides map[string]string, lookup lookupEnv) error {
	for k, v := range *dst {
		if _, replaced := overrides[k]; replaced {
			continue
		}
		value, err := ExpandEnv(v, lookup)
		if err != nil {
			return err
		}
		(*dst)[k] = value
	}
	if len(overrides) > 0 && *dst == nil {
		*dst = make(map[string]string, len(overrides))
	}
	for k, v := range overrides {
		(*dst)[k] = v
	}
	return nil
}
