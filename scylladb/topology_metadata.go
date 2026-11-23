// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package scylladb

import (
	"context"
	"errors"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlroute"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
)

func observe(ctx context.Context, r topologyReader, route route, keyspace string) (observation, error) {
	var out observation
	read := func(query string, args ...any) ([]map[string]any, error) {
		rows, err := r.rows(ctx, route.ID, query, args...)
		if err != nil {
			return nil, topologyFailure(ctx, err)
		}
		if len(rows) > metadataRowLimit(query) {
			return nil, ErrTopology
		}
		return rows, nil
	}
	one := func(query string, args ...any) (map[string]any, error) {
		rows, err := read(query, args...)
		if err != nil {
			return nil, err
		}
		if len(rows) != 1 {
			return nil, ErrTopology
		}
		return rows[0], nil
	}
	row, err := one(localQuery)
	if err != nil {
		return out, err
	}
	out.local, err = parseGossip(row)
	if err != nil {
		return out, err
	}
	out.cluster, _ = text(row, "cluster_name")
	if out.cluster == "" || out.local.id != route.ID || out.local.address != route.Address {
		return out, ErrTopology
	}
	out.schema, out.dc, out.release = out.local.schema, out.local.dc, out.local.release
	rows, err := read(portQuery)
	if err != nil {
		return out, err
	}
	if !matchesPort(rows, route.Port) {
		return out, ErrTopology
	}
	row, err = one(versionQuery)
	if err != nil {
		return out, err
	}
	version, vok := text(row, "version")
	build, bok := text(row, "build_id")
	if !vok || !version62.MatchString(version) || !bok || !buildHash.MatchString(build) || row["build_mode"] != "release" {
		return out, ErrTopology
	}
	out.member = Member{ID: route.ID, Address: route.Address, Port: route.Port, DC: out.dc, Rack: out.local.rack, Version: version, BuildID: build, BuildMode: "release", Tokens: out.local.tokens}
	rows, err = read(peersQuery)
	if err != nil {
		return out, err
	}
	out.peers = make(map[string]gossipNode, len(rows))
	for _, row := range rows {
		peer, err := parseGossip(row)
		if err != nil || peer.id == route.ID || peer.schema != out.schema {
			return out, ErrTopology
		}
		if _, duplicate := out.peers[peer.id]; duplicate {
			return out, ErrTopology
		}
		out.peers[peer.id] = peer
	}
	row, err = one(groupQuery)
	if err != nil {
		return out, err
	}
	if row["key"] != "raft_group0_id" {
		return out, ErrTopology
	}
	out.group, vok = uuid(row["value"])
	if !vok {
		return out, ErrTopology
	}
	groupID, _ := gocql.ParseUUID(out.group)
	rows, err = read(raftQuery, groupID)
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		group, gok := uuid(row["group_id"])
		id, iok := uuid(row["server_id"])
		if !gok || group != out.group || !iok || row["disposition"] != "CURRENT" || row["can_vote"] != true {
			return out, ErrTopology
		}
		out.voters = append(out.voters, id)
	}
	slices.Sort(out.voters)
	for i := 1; i < len(out.voters); i++ {
		if out.voters[i] == out.voters[i-1] {
			return out, ErrTopology
		}
	}
	rows, err = read(topologyQuery)
	if err != nil {
		return out, err
	}
	out.roster = make(map[string]rosterNode, len(rows))
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		id, iok := uuid(row["host_id"])
		dc, dok := text(row, "datacenter")
		rack, rok := text(row, "rack")
		release, vok := text(row, "release_version")
		tokens, tok := positiveInt(row["num_tokens"])
		if !iok || !dok || !rok || !vok || row["key"] != "topology" || row["transition_state"] != "" || row["topology_request"] != "" || row["global_topology_request"] != "" {
			return out, ErrTopology
		}
		if seen[id] {
			return out, ErrTopology
		}
		seen[id] = true
		// Historical retired rows do not belong to the active roster. Other
		// states (including zero-token normal coordinators) are unsupported.
		if row["node_state"] == "left" {
			continue
		}
		if row["node_state"] != "normal" || !tok || tokens > 65536 {
			return out, ErrTopology
		}
		values, tokenHash, ok := tokenSet(row["tokens"])
		if !ok || len(values) != tokens {
			return out, ErrTopology
		}
		out.roster[id] = rosterNode{dc, rack, release, tokenHash, tokens}
	}
	rows, err = read(keyspaceQuery, keyspace)
	if err != nil {
		return out, err
	}
	out.rf, err = parseReplication(rows, keyspace, out.dc, len(out.roster))
	if err != nil {
		return out, err
	}
	rows, err = read(tabletsQuery, keyspace)
	if err != nil {
		return out, err
	}
	// A present row, even initial_tablets=0, means tablets in ScyllaDB 6.2.
	if len(rows) != 0 {
		return out, ErrTopology
	}
	rows, err = read("DESCRIBE ONLY KEYSPACE " + quoteKeyspace(keyspace))
	if err != nil {
		return out, err
	}
	if !runtimeKeyspace(rows, keyspace, out.dc, out.rf) {
		return out, ErrTopology
	}
	return out, nil
}

var version62 = regexp.MustCompile(`^6\.2\.[0-9]+(?:-[0-9A-Za-z._-]+)?$`)
var buildHash = regexp.MustCompile(`^[0-9a-f]{40}$`)

func parseGossip(row map[string]any) (gossipNode, error) {
	id, iok := uuid(row["host_id"])
	schema, sok := uuid(row["schema_version"])
	ip, pok := row["rpc_address"].(net.IP)
	dc, dok := text(row, "data_center")
	rack, rok := text(row, "rack")
	release, vok := text(row, "release_version")

	tokens, tokenHash, tok := tokenSet(row["tokens"])
	if !iok || !sok || !pok || !usableIP(ip) || !dok || !rok || !vok || !tok {
		return gossipNode{}, ErrTopology
	}
	return gossipNode{id, ip.String(), dc, rack, release, schema, tokenHash, tokens, len(tokens)}, nil
}

func tokenSet(raw any) ([]string, string, bool) {
	tokens, ok := raw.([]string)
	if !ok || len(tokens) == 0 || len(tokens) > 65536 {
		return nil, "", false
	}
	tokens = slices.Clone(tokens)
	slices.Sort(tokens)
	for i, token := range tokens {
		n, err := strconv.ParseInt(token, 10, 64)
		if err != nil || strconv.FormatInt(n, 10) != token || i > 0 && tokens[i-1] == token {
			return nil, "", false
		}
	}
	return tokens, fieldhash.Sum(tokens...), true
}

func metadataRowLimit(query string) int {
	switch query {
	case topologyQuery:
		return maxTopologyRows
	case tableColumnQuery:
		return cqlschema.MaxColumns
	case tableViewsQuery:
		return 512
	default:
		return maxMembers
	}
}

func normalizeRoutes(routes []route) ([]route, error) {
	out, err := cqlroute.Normalize(routes)
	if err != nil {
		return nil, ErrTopology
	}
	return out, nil
}
func usableIP(ip net.IP) bool { return cqlroute.UsableIP(ip) }

func uuid(value any) (string, bool) {
	var id gocql.UUID
	switch v := value.(type) {
	case gocql.UUID:
		id = v
	case string:
		parsed, err := gocql.ParseUUID(v)
		if err != nil || parsed.String() != v {
			return "", false
		}
		id = parsed
	default:
		return "", false
	}
	return id.String(), id != (gocql.UUID{})
}
func text(row map[string]any, key string) (string, bool) {
	v, ok := row[key].(string)
	return v, ok && v != "" && len(v) <= 128 && utf8.ValidString(v) && strings.IndexFunc(v, unicode.IsControl) < 0
}
func positiveInt(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, v > 0 && v <= 1<<30
	case int32:
		return int(v), v > 0
	case int64:
		return int(v), v > 0 && v <= 1<<30
	default:
		return 0, false
	}
}
func topologyFailure(ctx context.Context, cause error) error {
	if err := ctx.Err(); err != nil {
		return errors.Join(ErrTopology, err)
	}
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(cause, err) {
			return errors.Join(ErrTopology, err)
		}
	}
	return ErrTopology
}
func parseReplication(rows []map[string]any, keyspace, dc string, members int) (int, error) {
	if len(rows) != 1 || rows[0]["keyspace_name"] != keyspace || rows[0]["durable_writes"] != true {
		return 0, ErrTopology
	}
	raw, ok := rows[0]["replication"].(map[string]string)
	if !ok || len(raw) != 2 || (raw["class"] != "NetworkTopologyStrategy" && raw["class"] != "org.apache.cassandra.locator.NetworkTopologyStrategy") {
		return 0, ErrTopology
	}
	rf, err := strconv.Atoi(raw[dc])
	if err != nil || rf < 1 || rf > members || strconv.Itoa(rf) != raw[dc] {
		return 0, ErrTopology
	}
	return rf, nil
}
func quoteKeyspace(name string) string { return `"` + name + `"` }

// Parse only the closed native keyspace descriptor structure. No arbitrary
// literals/comments/options can impersonate vnode policy or replication proof.
var keyspaceDescription = regexp.MustCompile(`(?s)^\s*CREATE\s+KEYSPACE\s+("[A-Za-z0-9_]+"|[A-Za-z][A-Za-z0-9_]*)\s+WITH\s+replication\s*=\s*\{\s*'([^'\x00-\x1f]{1,128})'\s*:\s*'([^'\x00-\x1f]{1,128})'\s*,\s*'([^'\x00-\x1f]{1,128})'\s*:\s*'([^'\x00-\x1f]{1,128})'\s*\}\s+AND\s+durable_writes\s*=\s*true\s+AND\s+tablets\s*=\s*\{\s*'enabled'\s*:\s*false\s*\}\s*;\s*$`)

func runtimeKeyspace(rows []map[string]any, keyspace, dc string, rf int) bool {
	if len(rows) != 1 {
		return false
	}
	row := rows[0]
	if row["type"] != "keyspace" || !descriptorName(row["keyspace_name"], keyspace) || !descriptorName(row["name"], keyspace) {
		return false
	}
	statement, ok := row["create_statement"].(string)
	if !ok || len(statement) > 4096 {
		return false
	}
	m := keyspaceDescription.FindStringSubmatch(statement)
	if len(m) != 6 || !descriptorIdentifier(m[1], keyspace) {
		return false
	}
	replication := map[string]string{m[2]: m[3]}
	if _, duplicate := replication[m[4]]; duplicate {
		return false
	}
	replication[m[4]] = m[5]
	return (replication["class"] == "org.apache.cassandra.locator.NetworkTopologyStrategy" || replication["class"] == "NetworkTopologyStrategy") && replication[dc] == strconv.Itoa(rf)
}
func descriptorName(raw any, name string) bool {
	v, ok := raw.(string)
	return ok && (v == name || v == quoteKeyspace(name))
}

func descriptorIdentifier(value, name string) bool {
	if strings.HasPrefix(value, `"`) {
		return value == quoteKeyspace(name)
	}
	return strings.ToLower(value) == name
}

func matchesPort(rows []map[string]any, port int) bool {
	if len(rows) == 0 || len(rows) > 2 {
		return false
	}
	seen := make(map[string]bool, len(rows))
	matched := false
	for _, row := range rows {
		name, ok := row["name"].(string)
		if !ok || (name != "native_transport_port" && name != "native_transport_port_ssl") || seen[name] {
			return false
		}
		seen[name] = true
		raw, ok := row["value"].(string)
		if !ok {
			return false
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 65535 || strconv.Itoa(n) != raw {
			return false
		}
		matched = matched || (n != 0 && n == port)
	}
	return matched
}
