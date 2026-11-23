// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package scylladb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqldescribe"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlname"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
)

// ErrEvidence means physical table identity, supported shape or absence is unproved.
var ErrEvidence = errors.New("cannot certify ScyllaDB table evidence")
var errTableAbsent = errors.New("runtime ScyllaDB table absent")

const (
	tableExtraQuery    = "SELECT table_name, cdc, committed_by_group0, partitioner, version FROM system_schema.scylla_tables WHERE keyspace_name = ? AND table_name = ? LIMIT 2"
	tableHeaderQuery   = "SELECT table_name, id, flags, default_time_to_live, extensions, comment, gc_grace_seconds, bloom_filter_fp_chance, caching, compaction, compression, crc_check_chance, read_repair_chance, dclocal_read_repair_chance, max_index_interval, memtable_flush_period_in_ms, min_index_interval, speculative_retry FROM system_schema.tables WHERE keyspace_name = ? AND table_name = ? LIMIT 2"
	tableColumnQuery   = "SELECT column_name, kind, position, type, clustering_order FROM system_schema.columns WHERE keyspace_name = ? AND table_name = ? LIMIT 257"
	tableIndexesQuery  = "SELECT index_name FROM system_schema.indexes WHERE keyspace_name = ? AND table_name = ? LIMIT 1"
	tableTriggersQuery = "SELECT trigger_name FROM system_schema.triggers WHERE keyspace_name = ? AND table_name = ? LIMIT 1"
	tableViewsQuery    = "SELECT view_name, base_table_name FROM system_schema.views WHERE keyspace_name = ? LIMIT 513"
)

type tableColumn struct {
	Name, Type, Kind, Order string
	Position                int
}
type tableEvidence struct {
	ID, Name, Fingerprint string
	SchemaVersion         string
	Columns               []tableColumn
	Flags                 []string
}

// Shape never grants ownership: the runner must separately bind the immutable
// table UUID to its protected journal receipt before issuing DROP.
func (e tableEvidence) matches(st Statement) bool {
	if e.ID == "" || st.Kind != CreateTable || e.Name != st.Name || len(e.Columns) != len(st.Columns) || !cqlschema.ValidateKeys(st) {
		return false
	}
	expected := make([]tableColumn, 0, len(st.Columns))
	for _, column := range st.Columns {
		if !evidenceName(column.Name, 128) {
			return false
		}
		c := tableColumn{Name: column.Name, Type: column.Type, Kind: "regular", Order: "none", Position: -1}
		if i := slices.Index(st.PartitionKey, column.Name); i >= 0 {
			c.Kind, c.Position = "partition_key", i
		}
		if i := slices.Index(st.ClusteringKey, column.Name); i >= 0 {
			c.Kind, c.Position, c.Order = "clustering", i, "asc"
		}
		expected = append(expected, c)
	}
	sortTableColumns(expected)
	return reflect.DeepEqual(expected, e.Columns)
}

func inspectTable(ctx context.Context, session *gocql.Session, target Topology, name string) (tableEvidence, error) {
	if session == nil {
		return tableEvidence{}, migrate.ErrInvalidArgument
	}
	return inspectTableFrom(ctx, sessionReader{session}, target, name, false)
}
func inspectTableFrom(ctx context.Context, reader topologyReader, target Topology, name string, control bool) (tableEvidence, error) {
	if ctx == nil || reader == nil || target.identity == "" || target.schema == "" || len(target.members) == 0 || len(target.members) > maxMembers || !cqlname.ValidKeyspace(target.keyspace) || !evidenceName(name, 48) || !control && cqlschema.ProtectedName(name) || control && name != "gomigrate_history" {
		return tableEvidence{}, migrate.ErrInvalidArgument
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return tableEvidence{}, err
	}
	var agreed tableEvidence
	for i, member := range target.members {
		current, err := readTableAt(ctx, reader, member.ID, target, name)
		if err != nil {
			return tableEvidence{}, err
		}
		if i == 0 {
			agreed = current
		} else if current.Fingerprint != agreed.Fingerprint {
			return tableEvidence{}, ErrEvidence
		}
	}
	// The supplied fresh snapshot is the initial bracket. Re-sampling all
	// membership/product/runtime policy also rejects stale callers and schema churn.
	after, err := inspectKeyspace(ctx, reader, target.keyspace)
	if err != nil {
		return tableEvidence{}, err
	}
	if after.identity != target.identity || after.schema != target.schema || !slices.Equal(after.members, target.members) {
		return tableEvidence{}, errors.Join(migrate.ErrPlanChanged, ErrTopology)
	}
	return agreed, nil
}

func evidenceRows(ctx context.Context, r topologyReader, host, query string, args ...any) ([]map[string]any, error) {
	rows, err := r.rows(ctx, host, query, args...)
	if err != nil {
		return nil, evidenceFailure(ctx, err)
	}
	if len(rows) > metadataRowLimit(query) {
		return nil, ErrEvidence
	}
	return rows, nil
}
func evidenceFailure(ctx context.Context, cause error) error {
	if ctx.Err() != nil {
		return errors.Join(ErrEvidence, ctx.Err())
	}
	for _, sentinel := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(cause, sentinel) {
			return errors.Join(ErrEvidence, sentinel)
		}
	}
	if errors.Is(cause, ErrTopology) {
		return errors.Join(ErrEvidence, ErrTopology)
	}
	return ErrEvidence
}

func readTableAt(ctx context.Context, r topologyReader, host string, target Topology, name string) (tableEvidence, error) {
	tables, err := evidenceRows(ctx, r, host, tableHeaderQuery, target.keyspace, name)
	if err != nil {
		return tableEvidence{}, err
	}
	columns, err := evidenceRows(ctx, r, host, tableColumnQuery, target.keyspace, name)
	if err != nil {
		return tableEvidence{}, err
	}
	extra, err := evidenceRows(ctx, r, host, tableExtraQuery, target.keyspace, name)
	if err != nil {
		return tableEvidence{}, err
	}
	if len(tables) > 1 || len(columns) > cqlschema.MaxColumns {
		return tableEvidence{}, ErrEvidence
	}
	if err := tableDependencies(ctx, r, host, target.keyspace, name); err != nil {
		return tableEvidence{}, err
	}
	out := tableEvidence{Name: name}
	if len(tables) == 0 {
		if len(columns) != 0 || len(extra) != 0 {
			return tableEvidence{}, ErrEvidence
		}
	} else {
		row := tables[0]
		id, ok := uuid(row["id"])
		flags, fok := stringSet(row["flags"])
		if !ok || row["table_name"] != name || !integerEquals(row["default_time_to_live"], 0) || !integerEquals(row["gc_grace_seconds"], 864000) || row["comment"] != "" || !defaultRawTableOptions(row) || !fok || len(columns) == 0 {
			return tableEvidence{}, ErrEvidence
		}
		if len(extra) != 1 || extra[0]["table_name"] != name || extra[0]["committed_by_group0"] != true || extra[0]["partitioner"] != "" || !emptyCDC(extra[0]["cdc"]) {
			return tableEvidence{}, ErrEvidence
		}
		schemaVersion, vok := uuid(extra[0]["version"])
		if !vok {
			return tableEvidence{}, ErrEvidence
		}
		out.ID, out.Flags, out.SchemaVersion = id, flags, schemaVersion
		for _, row := range columns {
			column, err := parseTableColumn(row)
			if err != nil {
				return tableEvidence{}, err
			}
			out.Columns = append(out.Columns, column)
		}
		sortTableColumns(out.Columns)
		if !validPhysicalColumns(out) {
			return tableEvidence{}, ErrEvidence
		}
	}
	if err := verifyRuntimeTable(ctx, r, host, target.keyspace, out); err != nil {
		return tableEvidence{}, err
	}
	data, err := json.Marshal(struct {
		Domain, Target, Keyspace string
		Table                    tableEvidence
	}{"go-migrate/scylladb/table/v1", target.identity, target.keyspace, out})
	if err != nil {
		return tableEvidence{}, ErrEvidence
	}
	digest := sha256.Sum256(data)
	out.Fingerprint = hex.EncodeToString(digest[:])
	return out, nil
}

func tableDependencies(ctx context.Context, r topologyReader, host, keyspace, name string) error {
	for _, q := range []string{tableIndexesQuery, tableTriggersQuery} {
		rows, err := evidenceRows(ctx, r, host, q, keyspace, name)
		if err != nil {
			return err
		}
		if len(rows) != 0 {
			return ErrEvidence
		}
	}
	views, err := evidenceRows(ctx, r, host, tableViewsQuery, keyspace)
	if err != nil {
		return err
	}
	for _, view := range views {
		base, bok := text(view, "base_table_name")
		v, vok := text(view, "view_name")
		if !bok || !vok || !evidenceName(base, 48) || !evidenceName(v, 48) || base == name || v == name {
			return ErrEvidence
		}
	}
	return nil
}

func parseTableColumn(row map[string]any) (tableColumn, error) {
	name, nok := text(row, "column_name")
	typ, tok := text(row, "type")
	kind, kok := text(row, "kind")
	order, ook := text(row, "clustering_order")
	native, valid := cqlschema.NativeType(typ)
	position, pok := signedMetadataInt(row["position"])
	if !nok || !evidenceName(name, 128) || !tok || !valid || !kok || !ook || !pok {
		return tableColumn{}, ErrEvidence
	}
	// ScyllaDB 6.2 reports NONE/ASC, unlike Cassandra's lowercase values.
	order = strings.ToLower(order)
	switch kind {
	case "regular":
		if position != -1 || order != "none" {
			return tableColumn{}, ErrEvidence
		}
	case "partition_key":
		if position < 0 || position >= cqlschema.MaxKeyColumns || order != "none" {
			return tableColumn{}, ErrEvidence
		}
	case "clustering":
		if position < 0 || position >= cqlschema.MaxKeyColumns || order != "asc" {
			return tableColumn{}, ErrEvidence
		}
	default:
		return tableColumn{}, ErrEvidence
	}
	return tableColumn{Name: name, Type: native, Kind: kind, Order: order, Position: position}, nil
}
func sortTableColumns(cols []tableColumn) {
	slices.SortFunc(cols, func(a, b tableColumn) int { return strings.Compare(a.Name, b.Name) })
}
func validPhysicalColumns(e tableEvidence) bool {
	derived := Statement{Kind: CreateTable, Name: e.Name}
	partition, clustering := make(map[int]string), make(map[int]string)
	counter := false
	for i, c := range e.Columns {
		if i > 0 && e.Columns[i-1].Name == c.Name {
			return false
		}
		derived.Columns = append(derived.Columns, Column{Name: c.Name, Type: c.Type})
		switch c.Kind {
		case "partition_key":
			if partition[c.Position] != "" {
				return false
			}
			partition[c.Position] = c.Name
		case "clustering":
			if clustering[c.Position] != "" {
				return false
			}
			clustering[c.Position] = c.Name
		default:
			counter = counter || c.Type == "counter"
		}
	}
	if len(partition)+len(clustering) > cqlschema.MaxKeyColumns {
		return false
	}
	for i := range len(partition) {
		if partition[i] == "" {
			return false
		}
		derived.PartitionKey = append(derived.PartitionKey, partition[i])
	}
	for i := range len(clustering) {
		if clustering[i] == "" {
			return false
		}
		derived.ClusteringKey = append(derived.ClusteringKey, clustering[i])
	}
	if !cqlschema.ValidateKeys(derived) {
		return false
	}
	flags := []string{"compound"}
	if counter {
		flags = append(flags, "counter")
	}
	return slices.Equal(flags, e.Flags)
}
func evidenceName(s string, max int) bool {
	if len(s) == 0 || len(s) > max {
		return false
	}
	for _, c := range s {
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
func signedMetadataInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, n >= -1 && n <= 1<<30
	case int32:
		return int(n), n >= -1
	case int64:
		return int(n), n >= -1 && n <= 1<<30
	default:
		return 0, false
	}
}
func integerEquals(v any, want int) bool { n, ok := signedMetadataInt(v); return ok && n == want }
func stringSet(v any) ([]string, bool) {
	values, ok := v.([]string)
	if !ok || len(values) == 0 || len(values) > 2 {
		return nil, false
	}
	values = slices.Clone(values)
	slices.Sort(values)
	for i, v := range values {
		if !evidenceName(v, 128) || i > 0 && values[i-1] == v {
			return nil, false
		}
	}
	return values, true
}
func emptyCDC(v any) bool {
	if v == nil {
		return true
	}
	m, ok := v.(map[string]string)
	return ok && len(m) == 0
}

func tableDescribeQuery(keyspace, name string) string {
	return "DESCRIBE TABLE " + cqlschema.Quote(keyspace) + "." + cqlschema.Quote(name) + " WITH INTERNALS"
}
func missingRuntimeTable(query string, err error) bool {
	tokens, ok := cqldescribe.Tokenize(query)
	if !ok || len(tokens) != 7 || tokens[0].Text != "DESCRIBE" || tokens[1].Text != "TABLE" || tokens[2].Kind != 'i' || tokens[3].Text != "." || tokens[4].Kind != 'i' || tokens[5].Text != "WITH" || tokens[6].Text != "INTERNALS" {
		return false
	}
	var request gocql.RequestError
	return errors.As(err, &request) && request.Code() == gocql.ErrCodeInvalid && request.Message() == fmt.Sprintf("Table '%s' not found in keyspace '%s'", tokens[4].Text, tokens[2].Text)
}
func verifyRuntimeTable(ctx context.Context, r topologyReader, host, keyspace string, e tableEvidence) error {
	rows, err := r.rows(ctx, host, tableDescribeQuery(keyspace, e.Name))
	if errors.Is(err, errTableAbsent) {
		if e.ID == "" {
			return nil
		}
		return ErrEvidence
	}
	if err != nil {
		return evidenceFailure(ctx, err)
	}
	if e.ID == "" || len(rows) != 1 {
		return ErrEvidence
	}
	row := rows[0]
	text, ok := row["create_statement"].(string)
	if !ok || row["type"] != "table" || !descriptorName(row["name"], e.Name) || !descriptorName(row["keyspace_name"], keyspace) || !runtimeTableMatches(text, keyspace, e) {
		return ErrEvidence
	}
	return nil
}

func inspectJournalTable(ctx context.Context, session *gocql.Session, keyspace string) (string, bool, error) {
	if session == nil {
		return "", false, migrate.ErrInvalidArgument
	}
	return inspectJournalTableFrom(ctx, sessionReader{session}, keyspace)
}
func inspectJournalTableFrom(ctx context.Context, reader topologyReader, keyspace string) (string, bool, error) {
	target, err := inspectKeyspace(ctx, reader, keyspace)
	if err != nil {
		return "", false, err
	}
	e, err := inspectTableFrom(ctx, reader, target, "gomigrate_history", true)
	if err != nil {
		return "", false, err
	}
	if e.ID == "" {
		return "", false, nil
	}
	expected := Statement{Kind: CreateTable, Name: "gomigrate_history", Columns: []Column{{Name: "slot", Type: "text"}, {Name: "identity", Type: "text"}, {Name: "revision", Type: "bigint"}, {Name: "payload", Type: "text"}}, PartitionKey: []string{"slot"}}
	if !e.matches(expected) {
		return "", false, ErrEvidence
	}
	return e.ID, true, nil
}
