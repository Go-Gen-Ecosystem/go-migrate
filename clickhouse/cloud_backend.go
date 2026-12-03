// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// A pinned Conn bypasses database/sql's ErrBadConn retry loop for all mutations.
func (r *CloudRunner) cloudExec(ctx context.Context, query string, args ...any) error {
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(ctx, query, args...)
	return err
}

const (
	cloudMaxSQL     = 4096
	cloudMaxRecords = 4096
	cloudMaxPayload = 8192
	cloudMaxBytes   = 16 << 20
	cloudSettings   = ` SETTINGS max_result_rows = 4098, max_result_bytes = 16777216, ` + completeReadSettings
	cloudIdentity   = `SELECT currentDatabase(), engine, toString(uuid) FROM system.databases WHERE name = ? LIMIT 2` + cloudSettings
	cloudCapability = `SELECT toUInt64(getSetting('keeper_map_strict_mode')), toUInt64(getSetting('database_replicated_allow_explicit_uuid')) SETTINGS keeper_map_strict_mode = 1, database_replicated_allow_explicit_uuid = 1, ` + completeReadSettings
	cloudObject     = `SELECT engine, toString(uuid), comment, sorting_key, primary_key, partition_key, sampling_key, create_table_query FROM system.tables WHERE database = ? AND name = ? LIMIT 2` + cloudSettings
	cloudColumns    = `SELECT name, type, default_kind, default_expression, toUInt64(position) FROM system.columns WHERE database = ? AND table = ? ORDER BY position LIMIT 1025` + cloudSettings
	cloudLogQuery   = `SELECT type, query, query_kind, current_database, user, initial_user, toUInt64(is_initial_query), query_id, initial_query_id, exception_code, log_comment FROM clusterAllReplicas('default', system.query_log) WHERE query_id = ? AND is_initial_query = 1 AND type != 'QueryStart' LIMIT 3 SETTINGS skip_unavailable_shards = 0, fallback_to_stale_replicas_for_distributed_queries = 0, max_parallel_replicas = 1, max_result_rows = 3, max_result_bytes = 32768, ` + completeReadSettings
)

var (
	cloudColumn = regexp.MustCompile("(?is)^(" + identifier + ")\\s+(" + columnType + ")$")
	cloudOrder  = regexp.MustCompile(`(?is)^\s*ENGINE\s*=\s*MergeTree(?:\s*\(\s*\))?\s+ORDER\s+BY\s+(.+)$`)
	cloudUnsafe = regexp.MustCompile(`(?i)\b(TTL|PROJECTION|CONSTRAINT|ATTACH|AS\s+SELECT)\b`)
	cloudIdent  = regexp.MustCompile("^" + identifier + "$")
	cloudTuple  = regexp.MustCompile(`(?is)^tuple\s*\((.*)\)$`)
)

type cloudDef struct {
	table, tail, key string
	columns          [][2]string
}

func cloudNormalize(s string) string {
	s = strings.ReplaceAll(s, "`", "")
	return strings.Join(strings.Fields(s), "")
}

func cloudKey(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if tuple := cloudTuple.FindStringSubmatch(s); tuple != nil {
		s = strings.TrimSpace(tuple[1])
	} else if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
		s = strings.TrimSpace(s[1 : len(s)-1])
		if s == "" {
			return "", false
		}
	}
	if s == "" {
		return "", true // Empty system primary_key and tuple() both have no keys.
	}
	parts := strings.Split(s, ",")
	for i, part := range parts {
		part = strings.TrimSpace(part)
		if !cloudIdent.MatchString(part) {
			return "", false
		}
		parts[i] = strings.Trim(part, "`")
	}
	return strings.Join(parts, ","), true
}

func cloudDefinition(statement string) (cloudDef, error) {
	m := createTable.FindStringSubmatch(statement)
	if m == nil || m[3] != "" || len(statement) > cloudMaxSQL || cloudUnsafe.MatchString(m[1]) {
		return cloudDef{}, migrate.ErrInvalidArgument
	}
	d := cloudDef{table: strings.Trim(m[2], "`"), tail: m[4]}
	if cloudUnsafe.MatchString(d.table) {
		return cloudDef{}, migrate.ErrInvalidArgument
	}
	depth, end := 0, -1
	for i, c := range d.tail {
		if c == '(' {
			depth++
		}
		if c == ')' {
			depth--
			if depth == 0 {
				end = i
				break
			}
		}
	}
	if end < 0 {
		return cloudDef{}, migrate.ErrInvalidArgument
	}
	order := cloudOrder.FindStringSubmatch(d.tail[end+1:])
	if order == nil {
		return cloudDef{}, migrate.ErrInvalidArgument
	}
	key, validKey := cloudKey(order[1])
	if !validKey {
		return cloudDef{}, migrate.ErrInvalidArgument
	}
	d.key = key
	seen := make(map[string]bool)
	for _, column := range strings.Split(d.tail[1:end], ",") {
		c := cloudColumn.FindStringSubmatch(strings.TrimSpace(column))
		if c == nil {
			return cloudDef{}, migrate.ErrInvalidArgument
		}
		name := strings.Trim(c[1], "`")
		if seen[name] || cloudUnsafe.MatchString(name) {
			return cloudDef{}, migrate.ErrInvalidArgument
		}
		seen[name] = true
		d.columns = append(d.columns, [2]string{name, strings.ToLower(cloudNormalize(c[2]))})
	}
	if d.key != "" {
		for _, key := range strings.Split(d.key, ",") {
			if !seen[key] {
				return cloudDef{}, migrate.ErrInvalidArgument
			}
		}
	}
	return d, nil
}

func (d cloudDef) shape() string {
	fields := make([]string, 0, 3+2*len(d.columns))
	fields = append(fields, "go-migrate/cloud/shape/v1", d.table, d.key)
	for _, col := range d.columns {
		fields = append(fields, col[0], col[1])
	}
	return digest(fields...)
}

func (r *CloudRunner) cloudBinding(ctx context.Context) (CloudBinding, error) {
	if r == nil || r.db == nil || ctx == nil {
		return CloudBinding{}, migrate.ErrInvalidArgument
	}
	rows, err := r.db.QueryContext(dispatchValues{ctx}, cloudIdentity, r.target.Database)
	if err != nil {
		return CloudBinding{}, readError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	var current, engine, id string
	if !rows.Next() {
		return CloudBinding{}, errors.Join(migrate.ErrApprovalTarget, finishRows(ctx, rows))
	}
	if err := rows.Scan(&current, &engine, &id); err != nil {
		return CloudBinding{}, readError(ctx, err)
	}
	if rows.Next() || current != r.target.Database || engine != "Shared" || !cloudUUID(id) {
		return CloudBinding{}, migrate.ErrApprovalTarget
	}
	if err := finishRows(ctx, rows); err != nil {
		return CloudBinding{}, err
	}
	var strict, explicit uint64
	if err := r.db.QueryRowContext(dispatchValues{ctx}, cloudCapability).Scan(&strict, &explicit); err != nil {
		return CloudBinding{}, readError(ctx, err)
	}
	if strict != 1 || explicit != 1 {
		return CloudBinding{}, ErrJournalState
	}
	return CloudBinding{Target: r.target, DatabaseUUID: id}, nil
}

func (r *CloudRunner) cloudUser(ctx context.Context) (string, error) {
	var user string
	if err := r.db.QueryRowContext(dispatchValues{ctx}, "SELECT currentUser()"+cloudSettings).Scan(&user); err != nil {
		return "", readError(ctx, err)
	}
	if user == "" || len(user) > 256 || !utf8.ValidString(user) || strings.ContainsAny(user, "\x00\r\n") {
		return "", ErrJournalState
	}
	return user, nil
}

type cloudObserved struct {
	exists              bool
	uuid, marker, shape string
}

func (r *CloudRunner) cloudObserve(ctx context.Context, table string) (cloudObserved, error) {
	rows, err := r.db.QueryContext(dispatchValues{ctx}, cloudObject, r.target.Database, table)
	if err != nil {
		return cloudObserved{}, readError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return cloudObserved{}, finishRows(ctx, rows)
	}
	var engine, uuid, marker, sorting, primary, partition, sampling, definition string
	if err := rows.Scan(&engine, &uuid, &marker, &sorting, &primary, &partition, &sampling, &definition); err != nil {
		return cloudObserved{}, readError(ctx, err)
	}
	key, validKey := cloudKey(sorting)
	primaryKey, validPrimary := cloudKey(primary)
	if rows.Next() || engine != "SharedMergeTree" || !cloudUUID(uuid) || partition != "" || sampling != "" || !validKey || !validPrimary ||
		primaryKey != key || len(definition) > cloudMaxPayload || cloudUnsafe.MatchString(definition) {
		return cloudObserved{}, ErrJournalState
	}
	if err := finishRows(ctx, rows); err != nil {
		return cloudObserved{}, err
	}
	columns, err := r.db.QueryContext(dispatchValues{ctx}, cloudColumns, r.target.Database, table)
	if err != nil {
		return cloudObserved{}, readError(ctx, err)
	}
	defer func() { _ = columns.Close() }()
	d := cloudDef{table: table, key: key}
	for columns.Next() {
		var name, typ, kind, expression string
		var position uint64
		if err := columns.Scan(&name, &typ, &kind, &expression, &position); err != nil {
			return cloudObserved{}, readError(ctx, err)
		}
		if len(d.columns) >= 1024 || position != uint64(len(d.columns)+1) || kind != "" || expression != "" || len(name)+len(typ) > 512 {
			return cloudObserved{}, ErrJournalState
		}
		d.columns = append(d.columns, [2]string{name, strings.ToLower(cloudNormalize(typ))})
	}
	if err := finishRows(ctx, columns); err != nil {
		return cloudObserved{}, err
	}
	if len(d.columns) == 0 {
		return cloudObserved{}, ErrJournalState
	}
	return cloudObserved{true, uuid, marker, d.shape()}, nil
}

func (r *CloudRunner) cloudMatch(ctx context.Context, c cloudRecord) error {
	object, err := r.cloudObserve(ctx, c.Table)
	if err != nil {
		return err
	}
	if !object.exists || object.uuid != c.TableUUID || object.marker != c.Marker || object.shape != c.Shape {
		return migrate.ErrPlanChanged
	}
	return nil
}

func (r *CloudRunner) cloudCompletionEvidence(ctx context.Context, c cloudRecord) error {
	rows, err := r.db.QueryContext(dispatchValues{ctx}, cloudLogQuery, c.QueryID)
	if err != nil {
		return errors.Join(ErrCloudUnresolved, readError(ctx, err))
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var kind, query, verb, database, user, initialUser, queryID, initialID, comment string
		var initial, code uint64
		if err := rows.Scan(&kind, &query, &verb, &database, &user, &initialUser, &initial, &queryID, &initialID, &code, &comment); err != nil {
			return errors.Join(ErrCloudUnresolved, readError(ctx, err))
		}
		count++
		if count > 1 || kind != "QueryFinish" || code != 0 || query != c.SQL || verb != "Create" || database != r.target.Database ||
			user != c.User || initialUser != c.User || initial != 1 || queryID != c.QueryID || initialID != c.QueryID || comment != c.Token {
			return ErrCloudUnresolved
		}
	}
	if err := finishRows(ctx, rows); err != nil {
		return errors.Join(ErrCloudUnresolved, err)
	}
	if count != 1 {
		return ErrCloudUnresolved
	}
	if err := r.cloudMatch(ctx, c); err != nil {
		return errors.Join(ErrCloudUnresolved, err)
	}
	return nil
}
