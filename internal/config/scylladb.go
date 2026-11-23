// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"errors"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

// ScyllaDBDriver selects native ScyllaDB CQL catalogs and connections.
const ScyllaDBDriver = "scylladb"

// ErrScyllaDBConfig identifies invalid ScyllaDB connection settings. It
// excludes transport, authentication and server failures.
var ErrScyllaDBConfig = errors.New("invalid ScyllaDB connection configuration")

var (
	errScyllaDBURI     = errors.New("invalid ScyllaDB connection URI")
	errScyllaDBConnect = errors.New("cannot connect to ScyllaDB")
	scyllaDBProfile    = cqlProfile{driver: ScyllaDBDriver, label: "ScyllaDB", plain: "scylladb", secure: "scylladbs", uriError: errScyllaDBURI, configError: ErrScyllaDBConfig, connectError: errScyllaDBConnect}
)

func isScyllaDBScheme(scheme string) bool { return scyllaDBProfile.scheme(scheme) }

// OpenScyllaDB opens a caller-owned cluster-aware native CQL session. The
// explicit scylladb/scylladbs URI selects one application keyspace. Credentials
// require scylladbs with verified TLS and system roots; seed DNS names and
// discovered peer IP addresses must each match their server certificates.
// MaxOpenConns bounds connections per host, plus the driver's control connection.
// Startup observes the earlier caller deadline or ConnectTimeout; a returned
// session is detached from startup cancellation and must be closed by its owner.
func OpenScyllaDB(ctx context.Context, db Database) (*gocql.Session, string, error) {
	c, err := parseScyllaDBConnection(db)
	if err != nil {
		return nil, "", errors.Join(ErrScyllaDBConfig, err)
	}
	return openCQLConnection(ctx, c, scyllaDBProfile)
}

func parseScyllaDBConnection(db Database) (cqlConnection, error) {
	return parseCQLConnection(db, scyllaDBProfile)
}
