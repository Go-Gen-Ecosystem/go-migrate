// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"context"
	"errors"

	"reflect"
	"slices"
	"strings"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
)

// ErrEvidence means table absence, identity or supported schema is unproved.
var ErrEvidence = errors.New("cannot certify Cassandra table evidence")

const (
	tableMetadataQuery   = "SELECT table_name, id, flags, default_time_to_live, cdc, extensions, comment, gc_grace_seconds FROM system_schema.tables WHERE keyspace_name = ? AND table_name = ? LIMIT 2"
	columnMetadataQuery  = "SELECT column_name, kind, position, type, clustering_order FROM system_schema.columns WHERE keyspace_name = ? AND table_name = ? LIMIT 257"
	indexMetadataQuery   = "SELECT index_name FROM system_schema.indexes WHERE keyspace_name = ? AND table_name = ? LIMIT 1"
	triggerMetadataQuery = "SELECT trigger_name FROM system_schema.triggers WHERE keyspace_name = ? AND table_name = ? LIMIT 1"
	viewMetadataQuery    = "SELECT view_name, base_table_name FROM system_schema.views WHERE keyspace_name = ? LIMIT 513"
)

type columnEvidence struct {
	Name, Type, Kind string
	Position         int
	Order            string
}

type tableEvidence struct {
	ID, Name     string
	Columns      []columnEvidence
	Flags        []string
	TTL, GCGrace int
	CDC          bool
	Fingerprint  string
}

// Caller must bind an existing ID to its journal ownership entry before DROP.
// Matching schema alone never grants ownership of an existing table.
func (e tableEvidence) matches(st Statement) bool {
	if e.ID == "" || st.Kind != CreateTable || e.Name != st.Name || len(st.Columns) != len(e.Columns) || !validateKeys(st) {
		return false
	}
	expected := make([]columnEvidence, 0, len(st.Columns))
	for _, column := range st.Columns {
		if !validCQLName(column.Name, 128) {
			return false
		}
		value := columnEvidence{Name: column.Name, Type: column.Type, Kind: "regular", Position: -1, Order: "none"}
		if i := slices.Index(st.PartitionKey, column.Name); i >= 0 {
			value.Kind, value.Position = "partition_key", i
		}
		if i := slices.Index(st.ClusteringKey, column.Name); i >= 0 {
			value.Kind, value.Position, value.Order = "clustering", i, "asc"
		}
		expected = append(expected, value)
	}
	sortColumns(expected)
	return reflect.DeepEqual(expected, e.Columns)
}

func inspectTable(ctx context.Context, session *gocql.Session, target targetSnapshot, name string) (tableEvidence, error) {
	if session == nil {
		return tableEvidence{}, migrate.ErrInvalidArgument
	}
	return inspectTableFrom(ctx, sessionMetadata{session}, target, name, false)
}

func inspectTableFrom(ctx context.Context, reader metadataReader, target targetSnapshot, name string, control bool) (tableEvidence, error) {
	if ctx == nil || reader == nil || target.Identity == "" || target.SchemaVersion == "" || len(target.Nodes) == 0 || len(target.Nodes) > maxTargetNodes || !validCQLName(name, 48) || !control && protectedName(name) {
		return tableEvidence{}, migrate.ErrInvalidArgument
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// The caller supplies its fresh readTarget snapshot. Reusing that initial
	// proof avoids another full metadata sweep; the final sweep must match its
	// complete membership and schema version, including for a stale caller.
	var agreed tableEvidence
	for i, node := range target.Nodes {
		current, err := readTableAt(bounded, reader, node.ID, target.Keyspace, name)
		if err != nil {
			return tableEvidence{}, err
		}
		if i == 0 {
			agreed = current
		} else if agreed.Fingerprint != current.Fingerprint {
			return tableEvidence{}, ErrEvidence
		}
	}
	after, err := readTargetFrom(bounded, reader, target.Keyspace)
	if err != nil {
		return tableEvidence{}, err
	}
	if target.Identity != after.Identity || target.SchemaVersion != after.SchemaVersion || !reflect.DeepEqual(target.Nodes, after.Nodes) {
		return tableEvidence{}, errors.Join(migrate.ErrPlanChanged, ErrTopology)
	}
	return agreed, nil
}

func readTableAt(ctx context.Context, reader metadataReader, host, keyspace, name string) (tableEvidence, error) {
	tables, err := reader.rows(ctx, host, tableMetadataQuery, keyspace, name)
	if err != nil {
		return tableEvidence{}, metadataFailure(ctx, ErrEvidence, err)
	}
	columns, err := reader.rows(ctx, host, columnMetadataQuery, keyspace, name)
	if err != nil {
		return tableEvidence{}, metadataFailure(ctx, ErrEvidence, err)
	}
	if len(tables) > 1 || len(columns) > maxColumns {
		return tableEvidence{}, ErrEvidence
	}
	if err := checkDependencies(ctx, reader, host, keyspace, name); err != nil {
		return tableEvidence{}, err
	}
	out := tableEvidence{Name: name}
	if len(tables) == 0 {
		if len(columns) != 0 {
			return tableEvidence{}, ErrEvidence
		}
		out.Fingerprint = tableFingerprint(out)
		if err := verifyRuntimeTable(ctx, reader, host, keyspace, out); err != nil {
			return tableEvidence{}, err
		}
		return out, nil
	}
	if len(columns) == 0 {
		return tableEvidence{}, ErrEvidence
	}
	row := tables[0]
	id, idOK := canonicalUUID(row["id"])
	ttl, ttlOK := metadataInt(row["default_time_to_live"])
	grace, graceOK := metadataInt(row["gc_grace_seconds"])
	flags, flagsOK := metadataStrings(row["flags"], 2)
	if row["table_name"] != name || !idOK || !ttlOK || ttl != 0 || !graceOK || grace != 864000 || row["cdc"] != false || row["comment"] != "" || !emptyExtensions(row["extensions"]) || !flagsOK {
		return tableEvidence{}, ErrEvidence
	}
	out.ID, out.TTL, out.GCGrace, out.Flags = id, ttl, grace, flags
	for _, row := range columns {
		column, err := readColumn(row)
		if err != nil {
			return tableEvidence{}, err
		}
		out.Columns = append(out.Columns, column)
	}
	sortColumns(out.Columns)
	derived := Statement{Kind: CreateTable, Name: name}
	partition, clustering := make(map[int]string), make(map[int]string)
	counter := false
	for i, column := range out.Columns {
		if i > 0 && out.Columns[i-1].Name == column.Name {
			return tableEvidence{}, ErrEvidence
		}
		derived.Columns = append(derived.Columns, Column{Name: column.Name, Type: column.Type})
		switch column.Kind {
		case "partition_key":
			if partition[column.Position] != "" {
				return tableEvidence{}, ErrEvidence
			}
			partition[column.Position] = column.Name
		case "clustering":
			if clustering[column.Position] != "" {
				return tableEvidence{}, ErrEvidence
			}
			clustering[column.Position] = column.Name
		default:
			counter = counter || column.Type == "counter"
		}
	}
	if len(partition)+len(clustering) > maxKeyColumns {
		return tableEvidence{}, ErrEvidence
	}
	for i := range len(partition) {
		if partition[i] == "" {
			return tableEvidence{}, ErrEvidence
		}
		derived.PartitionKey = append(derived.PartitionKey, partition[i])
	}
	for i := range len(clustering) {
		if clustering[i] == "" {
			return tableEvidence{}, ErrEvidence
		}
		derived.ClusteringKey = append(derived.ClusteringKey, clustering[i])
	}
	if !validateKeys(derived) {
		return tableEvidence{}, ErrEvidence
	}
	wantFlags := []string{"compound"}
	if counter {
		wantFlags = append(wantFlags, "counter")
	}
	if !slices.Equal(flags, wantFlags) {
		return tableEvidence{}, ErrEvidence
	}
	out.Fingerprint = tableFingerprint(out)
	if err := verifyRuntimeTable(ctx, reader, host, keyspace, out); err != nil {
		return tableEvidence{}, err
	}
	return out, nil
}

func checkDependencies(ctx context.Context, reader metadataReader, host, keyspace, name string) error {
	for _, query := range []string{indexMetadataQuery, triggerMetadataQuery} {
		rows, err := reader.rows(ctx, host, query, keyspace, name)
		if err != nil {
			return metadataFailure(ctx, ErrEvidence, err)
		}
		if len(rows) != 0 {
			return ErrEvidence
		}
	}
	views, err := reader.rows(ctx, host, viewMetadataQuery, keyspace)
	if err != nil {
		return metadataFailure(ctx, ErrEvidence, err)
	}
	if len(views) > 512 {
		return ErrEvidence
	}
	for _, view := range views {
		base, ok := metadataString(view, "base_table_name")
		_, nameOK := metadataString(view, "view_name")
		if !ok || !nameOK || base == name {
			return ErrEvidence
		}
	}
	return nil
}

func readColumn(row map[string]any) (columnEvidence, error) {
	name, nameOK := metadataString(row, "column_name")
	typeName, typeOK := metadataString(row, "type")
	kind, kindOK := metadataString(row, "kind")
	order, orderOK := metadataString(row, "clustering_order")
	position, positionOK := metadataInt(row["position"])
	native, nativeOK := cqlschema.NativeType(typeName)
	if !nameOK || !validCQLName(name, 128) || !typeOK || !nativeOK || !kindOK || !orderOK || !positionOK {
		return columnEvidence{}, ErrEvidence
	}
	switch kind {
	case "regular":
		if position != -1 || order != "none" {
			return columnEvidence{}, ErrEvidence
		}
	case "partition_key":
		if position < 0 || position >= maxKeyColumns || order != "none" {
			return columnEvidence{}, ErrEvidence
		}
	case "clustering":
		if position < 0 || position >= maxKeyColumns || order != "asc" {
			return columnEvidence{}, ErrEvidence
		}
	default:
		return columnEvidence{}, ErrEvidence
	}
	return columnEvidence{Name: name, Type: native, Kind: kind, Position: position, Order: order}, nil
}

func sortColumns(columns []columnEvidence) {
	slices.SortFunc(columns, func(a, b columnEvidence) int { return strings.Compare(a.Name, b.Name) })
}

func metadataStrings(value any, max int) ([]string, bool) {
	values, ok := value.([]string)
	if !ok || len(values) == 0 || len(values) > max {
		return nil, false
	}
	out := slices.Clone(values)
	slices.Sort(out)
	for i, s := range out {
		if !validCQLName(s, 128) || i > 0 && out[i-1] == s {
			return nil, false
		}
	}
	return out, true
}

func emptyExtensions(value any) bool {
	switch extensions := value.(type) {
	case map[string][]byte:
		return len(extensions) == 0
	case map[string]any:
		return len(extensions) == 0
	default:
		return false
	}
}

func tableFingerprint(table tableEvidence) string { table.Fingerprint = ""; return evidenceHash(table) }

func qualifiedDDL(keyspace string, st Statement, createID string) (string, error) {
	if !validKeyspace(keyspace) {
		return "", migrate.ErrInvalidArgument
	}
	compiled, err := compileStatement([]byte(st.CQL))
	if err != nil || !reflect.DeepEqual(compiled, st) {
		return "", migrate.ErrInvalidArgument
	}
	qualified := quote(keyspace) + "." + quote(st.Name)
	if st.Kind == DropTable {
		if createID != "" {
			return "", migrate.ErrInvalidArgument
		}
		return "DROP TABLE " + qualified, nil
	}
	id, ok := canonicalUUID(createID)
	if !ok || id != createID {
		return "", migrate.ErrInvalidArgument
	}
	return "CREATE TABLE " + qualified + strings.TrimPrefix(st.CQL, "CREATE TABLE "+quote(st.Name)) + " WITH ID = " + id, nil
}

// The journal uses the same per-member evidence and dependency checks as
// application tables, with one narrowly admitted protected schema.
func inspectJournalTable(ctx context.Context, session *gocql.Session, keyspace string) (string, bool, error) {
	target, err := readTarget(ctx, session, keyspace)
	if err != nil {
		return "", false, err
	}
	table, err := inspectTableFrom(ctx, sessionMetadata{session}, target, "gomigrate_history", true)
	if err != nil {
		return "", false, err
	}
	if table.ID == "" {
		return "", false, nil
	}
	expected := Statement{Kind: CreateTable, Name: "gomigrate_history", Columns: []Column{{Name: "slot", Type: "text"}, {Name: "identity", Type: "text"}, {Name: "revision", Type: "bigint"}, {Name: "payload", Type: "text"}}, PartitionKey: []string{"slot"}}
	if !table.matches(expected) {
		return "", false, ErrEvidence
	}
	return table.ID, true, nil
}
