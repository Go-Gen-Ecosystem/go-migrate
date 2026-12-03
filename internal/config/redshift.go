// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net"
	"strings"

	"github.com/go-gen-ecosystem/go-migrate/internal/redshifttarget"
)

// RedshiftDriver selects the native Redshift runner, never a PostgreSQL runner.
const RedshiftDriver = "redshift"

// ErrRedshiftConfig contains no credentials, target selectors or TLS filenames.
var ErrRedshiftConfig = errors.New("invalid Redshift configuration; require explicit credentials, database, gomigrate_schema, gomigrate_namespace, gomigrate_generation and verified TLS")

var redshiftProfile = nativePGWireProfile{
	driver: RedshiftDriver, defaultPort: "5439", invalid: ErrRedshiftConfig,
	connect:           errors.New("cannot connect to Redshift; check the server, database, credentials and verified TLS settings"),
	privateParameters: []string{"gomigrate_namespace", "gomigrate_generation"},
	validateTarget: func(target nativePGWireTarget) bool {
		return target.tls.Get("sslmode") == "verify-full" && target.user != "" && target.password != "" && target.redshiftTarget().Validate() == nil
	},
}

func (target nativePGWireTarget) redshiftTarget() redshifttarget.Target {
	return redshifttarget.Target{Namespace: target.parameters.Get("gomigrate_namespace"), Database: target.database, Schema: target.schema, RestoreGeneration: target.parameters.Get("gomigrate_generation")}
}

// ParseRedshiftTarget validates the same explicit URI used by OpenRedshift.
// It performs no connection, DNS, certificate-file or ambient credential lookup.
// The returned canonical TCP authority contains no credentials. It is route
// evidence, not proof that a Redshift namespace exists at that address.
func ParseRedshiftTarget(db Database) (redshifttarget.Target, string, error) {
	target, err := redshiftProfile.parseTarget(db)
	if err != nil {
		return redshifttarget.Target{}, "", err
	}
	return target.redshiftTarget(), net.JoinHostPort(strings.ToLower(target.host), target.port), nil
}

// OpenRedshift opens a bounded authenticated pool with verified TLS, returning
// the independently expected namespace/database/schema/restore generation from
// that same parse. The caller must use the native runner to prove actual
// Redshift service identity before planning or executing a migration.
func OpenRedshift(ctx context.Context, db Database) (*sql.DB, redshifttarget.Target, error) {
	if ctx == nil {
		return nil, redshifttarget.Target{}, ErrRedshiftConfig
	}
	target, err := redshiftProfile.parseTarget(db)
	if err != nil {
		return nil, redshifttarget.Target{}, err
	}
	cfg, err := target.pgxConfig(cmp.Or(db.ConnectTimeout, defaultConnectTimeout))
	if err != nil {
		return nil, redshifttarget.Target{}, err
	}
	pool, err := redshiftProfile.openConfig(ctx, db, cfg)
	if err != nil {
		return nil, redshifttarget.Target{}, err
	}
	return pool, target.redshiftTarget(), nil
}
