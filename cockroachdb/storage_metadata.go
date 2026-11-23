// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/script"
)

const controlTable = "gomigrate_control"

const storageIdentityQuery = `SELECT crdb_internal.cluster_id()::STRING,
 pg_catalog.current_database(), d.oid::INT8, n.oid::INT8
 FROM pg_catalog.pg_database AS d CROSS JOIN pg_catalog.pg_namespace AS n
 WHERE d.datname = pg_catalog.current_database() AND n.nspname = $1`

const storageRelationQuery = `SELECT c.oid::INT8, c.relkind::STRING, c.reloptions IS NULL, c.relrowsecurity
 FROM pg_catalog.pg_class AS c JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
 WHERE n.nspname = $1 AND c.relname = $2`

type storageRelation struct {
	oid                       int64
	kind                      string
	plainOptions, rowSecurity bool
}

func (s storage) relation(ctx context.Context, tx *sql.Tx, name string) (storageRelation, error) {
	var r storageRelation
	err := tx.QueryRowContext(ctx, storageRelationQuery, s.schema, name).Scan(&r.oid, &r.kind, &r.plainOptions, &r.rowSecurity)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	if err != nil {
		return r, storageError(ctx, err)
	}
	if r.oid <= 0 || r.kind != "r" {
		return storageRelation{}, ErrControlState
	}
	return r, nil
}

func (s storage) target(ctx context.Context, tx *sql.Tx, controlID int64) (string, error) {
	var cluster, database string
	var databaseID, schemaID int64
	if err := tx.QueryRowContext(ctx, storageIdentityQuery, s.schema).Scan(&cluster, &database, &databaseID, &schemaID); err != nil {
		return "", errors.Join(migrate.ErrApprovalTarget, storageError(ctx, err))
	}
	if !plannerEpoch(cluster) || database == "" || database == "system" || databaseID <= 0 || schemaID <= 0 || controlID <= 0 {
		return "", migrate.ErrApprovalTarget
	}
	data, _ := json.Marshal([]any{cluster, database, databaseID, s.schema, schemaID, controlID})
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:]), nil
}

func (s storage) qualified(name string) string { return `"` + s.schema + `"."` + name + `"` }

func (s storage) object(ctx context.Context, tx *sql.Tx, name string) (objectEvidence, error) {
	if tx == nil || !userSchema(s.schema) || !statementIdentifier(name) || statementProtected(name) {
		return objectEvidence{}, migrate.ErrInvalidArgument
	}
	r, err := s.relation(ctx, tx, name)
	if err != nil || r.oid == 0 {
		return objectEvidence{}, err
	}
	definition, err := s.definition(ctx, tx, name)
	if err != nil {
		return objectEvidence{}, err
	}
	hash := sha256.Sum256([]byte(definition))
	return objectEvidence{OID: r.oid, Definition: hex.EncodeToString(hash[:])}, nil
}

func (s storage) definition(ctx context.Context, tx *sql.Tx, name string) (string, error) {
	query := `SELECT CASE WHEN octet_length(create_statement) <= 65536 THEN create_statement ELSE NULL END FROM [SHOW CREATE TABLE ` + s.qualified(name) + `]`
	var definition sql.NullString
	if err := tx.QueryRowContext(ctx, query).Scan(&definition); err != nil {
		return "", storageError(ctx, err)
	}
	if !definition.Valid || definition.String == "" {
		return "", ErrControlState
	}
	return definition.String, nil
}

func (s storage) controlShape(ctx context.Context, tx *sql.Tx, r storageRelation) error {
	if r.oid <= 0 || r.kind != "r" || !r.plainOptions || r.rowSecurity {
		return ErrControlState
	}
	if err := s.controlColumns(ctx, tx); err != nil {
		return err
	}
	if err := s.controlConstraints(ctx, tx, r.oid); err != nil {
		return err
	}
	if err := s.controlIndexes(ctx, tx, r.oid); err != nil {
		return err
	}
	var triggers int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pg_catalog.pg_trigger WHERE tgrelid = $1 AND NOT tgisinternal`, r.oid).Scan(&triggers); err != nil {
		return storageError(ctx, err)
	}
	if triggers != 0 {
		return ErrControlState
	}
	definition, err := s.definition(ctx, tx, controlTable)
	if err != nil {
		return err
	}
	// Defaults, generated values, constraints and indexes were checked above.
	// Reject TTL/locality/storage suffixes, including options absent from the
	// PostgreSQL compatibility catalogs. FAMILY declarations remain inside ().
	h := pgStorageTokens{sql: definition}
	for token := h.next(); token != ""; token = h.next() {
		if token != "(" {
			continue
		}
		depth := 1
		for depth > 0 {
			token = h.next()
			if token == "" {
				return ErrControlState
			}
			if token == "(" {
				depth++
			}
			if token == ")" {
				depth--
			}
		}
		h.take(";")
		if h.next() != "" {
			return ErrControlState
		}
		return nil
	}
	return ErrControlState
}

func (s storage) controlColumns(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT column_name, data_type, is_nullable, column_default, is_generated
 FROM information_schema.columns WHERE table_catalog = pg_catalog.current_database()
 AND table_schema = $1 AND table_name = $2 ORDER BY ordinal_position LIMIT 5`, s.schema, controlTable)
	if err != nil {
		return storageError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	names := []string{"singleton", "epoch", "revision", "payload"}
	types := []string{"boolean", "uuid", "bigint", "jsonb"}
	i := 0
	for rows.Next() {
		var name, typ, nullable, generated string
		var def sql.NullString
		if err := rows.Scan(&name, &typ, &nullable, &def, &generated); err != nil {
			return storageError(ctx, err)
		}
		if i >= len(names) || name != names[i] || typ != types[i] || nullable != "NO" || def.Valid || generated != "NEVER" {
			return ErrControlState
		}
		i++
	}
	if err := rows.Err(); err != nil {
		return storageError(ctx, err)
	}
	if i != len(names) {
		return ErrControlState
	}
	return nil
}

func (s storage) controlConstraints(ctx context.Context, tx *sql.Tx, oid int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT contype::STRING, convalidated,
 CASE WHEN octet_length(pg_catalog.pg_get_constraintdef(oid)) <= 1024 THEN pg_catalog.pg_get_constraintdef(oid) ELSE NULL END
 FROM pg_catalog.pg_constraint WHERE conrelid = $1 LIMIT 3`, oid)
	if err != nil {
		return storageError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	primary, check := false, false
	for rows.Next() {
		var kind string
		var valid bool
		var def sql.NullString
		if err := rows.Scan(&kind, &valid, &def); err != nil {
			return storageError(ctx, err)
		}
		if !valid || !def.Valid {
			return ErrControlState
		}
		h := pgStorageTokens{sql: def.String}
		var b strings.Builder
		for token := h.next(); token != ""; token = h.next() {
			b.WriteString(strings.ToUpper(strings.Trim(token, `"`)))
		}
		switch b.String() {
		case "PRIMARYKEY(SINGLETON)", "PRIMARYKEY(SINGLETONASC)":
			if primary || kind != "p" {
				return ErrControlState
			}
			primary = true
		case "CHECK(SINGLETON)", "CHECK((SINGLETON))":
			if check || kind != "c" {
				return ErrControlState
			}
			check = true
		default:
			return ErrControlState
		}
	}
	if err := rows.Err(); err != nil {
		return storageError(ctx, err)
	}
	if !primary || !check {
		return ErrControlState
	}
	return nil
}

func (s storage) controlIndexes(ctx context.Context, tx *sql.Tx, oid int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT indisprimary, indisunique, indisvalid, indkey::STRING, indexprs IS NULL, indpred IS NULL
 FROM pg_catalog.pg_index WHERE indrelid = $1 LIMIT 2`, oid)
	if err != nil {
		return storageError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var primary, unique, valid, plain, unfiltered bool
		var key string
		if err := rows.Scan(&primary, &unique, &valid, &key, &plain, &unfiltered); err != nil {
			return storageError(ctx, err)
		}
		if count != 0 || !primary || !unique || !valid || key != "1" || !plain || !unfiltered {
			return ErrControlState
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return storageError(ctx, err)
	}
	if count != 1 {
		return ErrControlState
	}
	return nil
}

type pgStorageTokens struct{ sql string }

func (h *pgStorageTokens) next() string {
	token, rest := script.PostgresToken(h.sql)
	h.sql = rest
	return token
}
func (h *pgStorageTokens) take(want string) bool {
	token, rest := script.PostgresToken(h.sql)
	if token != want {
		return false
	}
	h.sql = rest
	return true
}

func (s storage) createControlSQL() string {
	return fmt.Sprintf(`CREATE TABLE %s (singleton BOOL PRIMARY KEY, epoch UUID NOT NULL, revision INT8 NOT NULL, payload JSONB NOT NULL, CONSTRAINT check_singleton CHECK (singleton))`, s.qualified(controlTable))
}
