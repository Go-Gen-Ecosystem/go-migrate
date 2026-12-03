// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package redshift

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
)

type physicalColumn struct {
	name     string
	oid, mod int64
	notNull  bool
}
type objectState struct {
	exists                                     bool
	id                                         int64
	created, owner, marker, incarnation, shape string
	columns                                    []physicalColumn
}

// Only documented local PG catalog fields are used. relcreationtime and OID
// are evidence, not a claim of globally nonreusable identity across restores.
const objectQuery = `SELECT c.reloid::BIGINT,c.relcreationtime::VARCHAR(64),c.relkind::VARCHAR(8),c.relowner::VARCHAR(64),c.reldiststyle::INTEGER,COALESCE(d.description,''),COALESCE(OCTET_LENGTH(d.description),0)::INTEGER
FROM pg_catalog.pg_class_info c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
LEFT JOIN pg_catalog.pg_description d ON d.objoid=c.reloid AND d.objsubid=0 AND d.classoid='pg_class'::regclass
WHERE n.nspname=$1 AND c.relname=$2 LIMIT 2`
const columnsQuery = `SELECT a.attname::VARCHAR(128),a.atttypid::BIGINT,a.atttypmod::INTEGER,a.attnotnull,a.atthasdef,a.attisdropped,a.attnum::INTEGER
FROM pg_catalog.pg_attribute a WHERE a.attrelid=$1 AND a.attnum>0 ORDER BY a.attnum LIMIT 257`
const layoutQuery = `SELECT column_name,encoding,distkey,sortkey,COALESCE(column_acl,''),COALESCE(remarks,'')
FROM svv_redshift_columns WHERE database_name=$1 AND schema_name=$2 AND table_name=$3 ORDER BY ordinal_position LIMIT 257`
const constraintsQuery = `SELECT COUNT(*) FROM pg_catalog.pg_constraint WHERE conrelid=$1 OR confrelid=$1`
const dependenciesQuery = `SELECT COUNT(*) FROM pg_catalog.pg_depend WHERE refobjid=$1 AND deptype='n'`

const superuserQuery = `SELECT usesuper FROM pg_catalog.pg_user WHERE usename=current_user`
const securityAdminQuery = `SELECT user_is_member_of(current_user,'sys:secadmin')`
const rlsPoliciesQuery = `SELECT COUNT(*) FROM svv_rls_attached_policy WHERE relschema=$1 AND relname=$2`
const maskingPoliciesQuery = `SELECT COUNT(*) FROM svv_attached_masking_policy WHERE schema_name=$1 AND table_name=$2`

// Policy views hide rows from ordinary users. A zero count is evidence only
// after proving visibility; table ownership by itself does not grant it.
// The caller holds the candidate's ACCESS EXCLUSIVE lock for these checks.
func noPolicies(ctx context.Context, tx *sql.Tx, schema, name string) error {
	var visible bool
	if err := tx.QueryRowContext(ctx, superuserQuery).Scan(&visible); err != nil {
		return databaseError(ctx, err)
	}
	if !visible {
		if err := tx.QueryRowContext(ctx, securityAdminQuery).Scan(&visible); err != nil {
			return databaseError(ctx, err)
		}
	}
	if !visible {
		return fmt.Errorf("redshift rollback requires visibility of attached security policies: %w", ErrEvidence)
	}
	for _, query := range []string{rlsPoliciesQuery, maskingPoliciesQuery} {
		var count int64
		if err := tx.QueryRowContext(ctx, query, schema, name).Scan(&count); err != nil {
			return databaseError(ctx, err)
		}
		if count != 0 {
			return errors.Join(migrate.ErrPlanChanged, ErrEvidence)
		}
	}
	return nil
}

func readObject(ctx context.Context, q queryer, schema, name, database string) (objectState, error) {
	rows, err := q.QueryContext(ctx, objectQuery, schema, name)
	if err != nil {
		return objectState{}, databaseError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	var o objectState
	var kind string
	var dist int
	var commentBytes int
	if !rows.Next() {
		if err = rows.Err(); err != nil {
			return o, databaseError(ctx, err)
		}
		return o, nil
	}
	if err = rows.Scan(&o.id, &o.created, &kind, &o.owner, &dist, &o.marker, &commentBytes); err != nil {
		return o, databaseError(ctx, err)
	}
	if rows.Next() {
		return objectState{}, ErrEvidence
	}
	if err = rows.Err(); err != nil {
		return o, databaseError(ctx, err)
	}
	if err = rows.Close(); err != nil {
		return o, databaseError(ctx, err)
	}
	if o.id <= 0 || o.created == "" || len(o.created) > 64 || o.owner == "" || kind != "r" || dist != 0 || commentBytes != len(o.marker) {
		return objectState{}, ErrEvidence
	}
	o.exists = true
	o.incarnation = fieldhash.Sum("redshift/incarnation/v1", strconv.FormatInt(o.id, 10), o.created, o.owner)
	cols, err := q.QueryContext(ctx, columnsQuery, o.id)
	if err != nil {
		return o, databaseError(ctx, err)
	}
	defer func() { _ = cols.Close() }()
	parts := []string{"redshift/shape/v1", schema, name, o.owner, strconv.Itoa(dist)}
	for cols.Next() {
		var c physicalColumn
		var defaults, dropped bool
		var ordinal int
		if err = cols.Scan(&c.name, &c.oid, &c.mod, &c.notNull, &defaults, &dropped, &ordinal); err != nil {
			return o, databaseError(ctx, err)
		}
		if len(o.columns) >= 256 || !identifier.MatchString(c.name) || defaults || dropped || ordinal != len(o.columns)+1 {
			return o, ErrEvidence
		}
		o.columns = append(o.columns, c)
		parts = append(parts, c.name, strconv.FormatInt(c.oid, 10), strconv.FormatInt(c.mod, 10), strconv.FormatBool(c.notNull))
	}
	if err = cols.Err(); err != nil {
		return o, databaseError(ctx, err)
	}
	if err = cols.Close(); err != nil {
		return o, databaseError(ctx, err)
	}
	if len(o.columns) == 0 {
		return o, ErrEvidence
	}
	layout, err := q.QueryContext(ctx, layoutQuery, database, schema, name)
	if err != nil {
		return o, databaseError(ctx, err)
	}
	defer func() { _ = layout.Close() }()
	i := 0
	for layout.Next() {
		var n, encoding, acl, remarks string
		var distkey bool
		var sortkey int
		if err = layout.Scan(&n, &encoding, &distkey, &sortkey, &acl, &remarks); err != nil {
			return o, databaseError(ctx, err)
		}
		if i >= len(o.columns) || n != o.columns[i].name || encoding != "none" && encoding != "raw" || distkey || sortkey != 0 || acl != "" || remarks != "" {
			return o, ErrEvidence
		}
		i++
	}
	if err = layout.Err(); err != nil {
		return o, databaseError(ctx, err)
	}
	if err = layout.Close(); err != nil {
		return o, databaseError(ctx, err)
	}
	if i != len(o.columns) {
		return o, ErrEvidence
	}
	for _, query := range []string{constraintsQuery, dependenciesQuery} {
		var n int64
		if err = q.QueryRowContext(ctx, query, o.id).Scan(&n); err != nil {
			return o, databaseError(ctx, err)
		}
		if n != 0 {
			return o, ErrEvidence
		}
	}
	o.shape = fieldhash.Sum(parts...)
	return o, nil
}

func scalarColumn(c Column) physicalColumn {
	ids := map[string]int64{"SMALLINT": 21, "INTEGER": 23, "BIGINT": 20, "BOOLEAN": 16, "REAL": 700, "DATE": 1082, "TIMESTAMP": 1114, "VARCHAR": 1043}
	mod := int64(-1)
	if c.Type == "VARCHAR" {
		mod = 260
	}
	return physicalColumn{c.Name, ids[c.Type], mod, c.NotNull}
}

func (o objectState) matches(s Statement) bool {
	if !o.exists || len(o.columns) != len(s.Columns) {
		return false
	}
	for i, c := range s.Columns {
		if o.columns[i] != scalarColumn(c) {
			return false
		}
	}
	return true
}

func markerSQL(schema, name, marker string) string {
	return "COMMENT ON TABLE " + qualified(schema, name) + " IS 'gomigrate:redshift:v1:" + marker + "'"
}
func tableMarker(comment string) string {
	if !strings.HasPrefix(comment, "gomigrate:redshift:v1:") {
		return ""
	}
	return strings.TrimPrefix(comment, "gomigrate:redshift:v1:")
}

func oneRow(result sql.Result) error {
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return ErrControlState
	}
	return nil
}
