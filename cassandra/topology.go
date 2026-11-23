// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// ErrTopology means that the full physical target cannot be certified.
var ErrTopology = errors.New("cannot certify the Cassandra target topology")

const (
	maxTargetNodes        = 64
	maxMetadataRows       = 1024
	localMetadataQuery    = "SELECT host_id, cluster_name, data_center, rack, release_version, schema_version, rpc_address, rpc_port FROM system.local WHERE key = 'local'"
	peerMetadataQuery     = "SELECT host_id, data_center, rack, release_version, schema_version, native_address, native_port FROM system.peers_v2 LIMIT 65"
	keyspaceMetadataQuery = "SELECT keyspace_name, durable_writes, replication FROM system_schema.keyspaces WHERE keyspace_name = ?"
)

type targetNode struct {
	ID, Address       string
	Port              int
	DC, Rack, Release string
}

type targetSnapshot struct {
	Identity, ControlScope, Keyspace, SchemaVersion string
	Nodes                                           []targetNode
	Replication                                     map[string]string
	Durable                                         bool
}

type nodeRoute struct {
	ID, Address string
	Port        int
}

type metadataReader interface {
	routes() ([]nodeRoute, error)
	rows(context.Context, string, string, ...any) ([]map[string]any, error)
}

type sessionMetadata struct{ session *gocql.Session }

func (m sessionMetadata) routes() ([]nodeRoute, error) {
	if m.session == nil || m.session.Closed() {
		return nil, ErrTopology
	}
	hosts := m.session.GetHosts()
	if len(hosts) == 0 || len(hosts) > maxTargetNodes {
		return nil, ErrTopology
	}
	out := make([]nodeRoute, 0, len(hosts))
	for _, host := range hosts {
		if host == nil || !host.IsUp() {
			return nil, ErrTopology
		}
		id, ok := canonicalUUID(host.HostID())
		address := host.ConnectAddress()
		if !ok || !usableAddress(address) || host.Port() < 1 || host.Port() > 65535 {
			return nil, ErrTopology
		}
		out = append(out, nodeRoute{ID: id, Address: address.String(), Port: host.Port()})
	}
	return normalizedRoutes(out)
}

func (m sessionMetadata) rows(ctx context.Context, host, query string, params ...any) ([]map[string]any, error) {
	iter := m.session.Query(query, params...).SetHostID(host).RetryPolicy(&gocql.SimpleRetryPolicy{NumRetries: 0}).PageSize(maxMetadataRows + 1).IterContext(ctx)
	var rows []map[string]any
	for {
		row := make(map[string]any)
		if !iter.MapScan(row) {
			break
		}
		if len(rows) >= maxMetadataRows {
			_ = iter.Close()
			return nil, ErrEvidence
		}
		rows = append(rows, row)
	}
	if err := iter.Close(); err != nil {
		if ctx.Err() == nil && missingDescribedTable(query, err) {
			return nil, errRuntimeTableAbsent
		}
		return nil, metadataFailure(ctx, ErrEvidence, err)
	}
	return rows, nil
}

func readTarget(ctx context.Context, session *gocql.Session, keyspace string) (targetSnapshot, error) {
	if session == nil {
		return targetSnapshot{}, migrate.ErrInvalidArgument
	}
	return readTargetFrom(ctx, sessionMetadata{session}, keyspace)
}

func readTargetFrom(ctx context.Context, reader metadataReader, keyspace string) (targetSnapshot, error) {
	if ctx == nil || reader == nil || !validKeyspace(keyspace) {
		return targetSnapshot{}, migrate.ErrInvalidArgument
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := bounded.Err(); err != nil {
		return targetSnapshot{}, err
	}
	routes, err := reader.routes()
	if err != nil {
		return targetSnapshot{}, metadataFailure(bounded, ErrTopology, err)
	}
	routes, err = normalizedRoutes(routes)
	if err != nil {
		return targetSnapshot{}, err
	}
	views := make([]nodeObservation, len(routes))
	var out targetSnapshot
	out.Keyspace = keyspace
	for i, route := range routes {
		view, err := observeNode(bounded, reader, route)
		if err != nil {
			return targetSnapshot{}, err
		}
		views[i] = view
		rows, err := reader.rows(bounded, route.ID, keyspaceMetadataQuery, keyspace)
		if err != nil {
			return targetSnapshot{}, metadataFailure(bounded, ErrTopology, err)
		}
		replication, err := readReplication(rows, keyspace, view.Node.DC, len(routes))
		if err != nil {
			return targetSnapshot{}, err
		}
		if err := verifyRuntimeKeyspace(bounded, reader, route.ID, keyspace, replication); err != nil {
			return targetSnapshot{}, err
		}
		if i == 0 {
			out.Replication, out.Durable, out.SchemaVersion = replication, true, view.Schema
		} else if !reflect.DeepEqual(out.Replication, replication) || out.SchemaVersion != view.Schema || views[0].Cluster != view.Cluster || views[0].Node.DC != view.Node.DC {
			return targetSnapshot{}, ErrTopology
		}
		out.Nodes = append(out.Nodes, view.Node)
	}
	for i, view := range views {
		if len(view.Peers) != len(routes)-1 {
			return targetSnapshot{}, ErrTopology
		}
		for j, expected := range out.Nodes {
			if i == j {
				continue
			}
			peer, ok := view.Peers[expected.ID]
			if !ok || peer.Node != expected || peer.Schema != out.SchemaVersion {
				return targetSnapshot{}, ErrTopology
			}
		}
		// Membership and schema must remain unchanged across the whole sample.
		again, err := observeNode(bounded, reader, routes[i])
		if err != nil {
			return targetSnapshot{}, err
		}
		if !reflect.DeepEqual(view, again) {
			return targetSnapshot{}, ErrTopology
		}
		if err := verifyRuntimeKeyspace(bounded, reader, routes[i].ID, keyspace, out.Replication); err != nil {
			return targetSnapshot{}, err
		}
	}
	again, err := reader.routes()
	if err != nil {
		return targetSnapshot{}, metadataFailure(bounded, ErrTopology, err)
	}
	again, err = normalizedRoutes(again)
	if err != nil || !reflect.DeepEqual(routes, again) {
		return targetSnapshot{}, ErrTopology
	}
	// A schema UUID changes on our own DDL. It certifies this observation but is
	// deliberately excluded from the stable physical deployment identity.
	out.Identity = evidenceHash(struct {
		Domain, Keyspace, Cluster string
		Nodes                     []targetNode
		Replication               map[string]string
		Durable                   bool
	}{
		"go-migrate/cassandra/target/v1", keyspace, views[0].Cluster, out.Nodes, out.Replication, out.Durable,
	})
	out.ControlScope = evidenceHash(struct{ Domain, Keyspace, Cluster string }{"go-migrate/cassandra/control-scope/v1", keyspace, views[0].Cluster})
	return out, nil
}

type peerObservation struct {
	Node   targetNode
	Schema string
}
type nodeObservation struct {
	Node            targetNode
	Schema, Cluster string
	Peers           map[string]peerObservation
}

func observeNode(ctx context.Context, reader metadataReader, route nodeRoute) (nodeObservation, error) {
	rows, err := reader.rows(ctx, route.ID, localMetadataQuery)
	if err != nil {
		return nodeObservation{}, metadataFailure(ctx, ErrTopology, err)
	}
	if len(rows) != 1 {
		return nodeObservation{}, ErrTopology
	}
	local, err := readNodeRow(rows[0], "rpc_address", "rpc_port")
	cluster, ok := metadataString(rows[0], "cluster_name")
	if err != nil || !ok || local.Node.ID != route.ID || local.Node.Address != route.Address || local.Node.Port != route.Port {
		return nodeObservation{}, ErrTopology
	}
	peers, err := reader.rows(ctx, route.ID, peerMetadataQuery)
	if err != nil {
		return nodeObservation{}, metadataFailure(ctx, ErrTopology, err)
	}
	if len(peers) >= maxTargetNodes {
		return nodeObservation{}, ErrTopology
	}
	view := nodeObservation{Node: local.Node, Schema: local.Schema, Cluster: cluster, Peers: make(map[string]peerObservation, len(peers))}
	for _, row := range peers {
		peer, err := readNodeRow(row, "native_address", "native_port")
		if err != nil || peer.Node.ID == route.ID || peer.Schema != local.Schema {
			return nodeObservation{}, ErrTopology
		}
		if _, duplicate := view.Peers[peer.Node.ID]; duplicate {
			return nodeObservation{}, ErrTopology
		}
		view.Peers[peer.Node.ID] = peer
	}
	return view, nil
}

var cassandraRelease = regexp.MustCompile(`^5\.0\.[0-9]+$`)

func readNodeRow(row map[string]any, addressKey, portKey string) (peerObservation, error) {
	id, idOK := canonicalUUID(row["host_id"])
	schema, schemaOK := canonicalUUID(row["schema_version"])
	address, addressOK := row[addressKey].(net.IP)
	port, portOK := metadataInt(row[portKey])
	dc, dcOK := metadataString(row, "data_center")
	rack, rackOK := metadataString(row, "rack")
	release, releaseOK := metadataString(row, "release_version")
	if !idOK || !schemaOK || !addressOK || !usableAddress(address) || !portOK || port < 1 || port > 65535 || !dcOK || !rackOK || !releaseOK || !cassandraRelease.MatchString(release) {
		return peerObservation{}, ErrTopology
	}
	return peerObservation{Node: targetNode{ID: id, Address: address.String(), Port: port, DC: dc, Rack: rack, Release: release}, Schema: schema}, nil
}

func readReplication(rows []map[string]any, keyspace, dc string, members int) (map[string]string, error) {
	if len(rows) != 1 || rows[0]["keyspace_name"] != keyspace || rows[0]["durable_writes"] != true {
		return nil, ErrTopology
	}
	raw, ok := rows[0]["replication"].(map[string]string)
	if !ok || len(raw) != 2 || (raw["class"] != "NetworkTopologyStrategy" && raw["class"] != "org.apache.cassandra.locator.NetworkTopologyStrategy") {
		return nil, ErrTopology
	}
	rf, err := strconv.Atoi(raw[dc])
	if err != nil || rf < 1 || rf > members || raw[dc] != strconv.Itoa(rf) {
		return nil, ErrTopology
	}
	return map[string]string{"class": "org.apache.cassandra.locator.NetworkTopologyStrategy", dc: raw[dc]}, nil
}

func normalizedRoutes(routes []nodeRoute) ([]nodeRoute, error) {
	if len(routes) == 0 || len(routes) > maxTargetNodes {
		return nil, ErrTopology
	}
	out := slices.Clone(routes)
	slices.SortFunc(out, func(a, b nodeRoute) int { return strings.Compare(a.ID, b.ID) })
	addresses := make(map[string]bool, len(out))
	for i, route := range out {
		id, ok := canonicalUUID(route.ID)
		ip := net.ParseIP(route.Address)
		address := net.JoinHostPort(route.Address, strconv.Itoa(route.Port))
		if !ok || id != route.ID || !usableAddress(ip) || ip.String() != route.Address || route.Port < 1 || route.Port > 65535 || i > 0 && out[i-1].ID == route.ID || addresses[address] {
			return nil, ErrTopology
		}
		addresses[address] = true
	}
	return out, nil
}

func usableAddress(ip net.IP) bool { return ip != nil && !ip.IsUnspecified() && !ip.IsMulticast() }

func validKeyspace(name string) bool {
	lower := strings.ToLower(name)
	return validCQLName(name, 48) && lower != "system" && !strings.HasPrefix(lower, "system_")
}

func validCQLName(name string, max int) bool {
	if len(name) == 0 || len(name) > max {
		return false
	}
	for _, r := range name {
		if r != '_' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func canonicalUUID(value any) (string, bool) {
	var id gocql.UUID
	switch raw := value.(type) {
	case gocql.UUID:
		id = raw
	case string:
		parsed, err := gocql.ParseUUID(raw)
		if err != nil {
			return "", false
		}
		id = parsed
	default:
		return "", false
	}
	return id.String(), id != (gocql.UUID{})
}

func metadataString(row map[string]any, key string) (string, bool) {
	value, ok := row[key].(string)
	return value, ok && value != "" && len(value) <= 128 && utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}

func metadataInt(value any) (int, bool) {
	switch n := value.(type) {
	case int:
		return n, true
	case int32:
		return int(n), true
	case int64:
		if n < -1 || n > 1<<30 {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

func evidenceHash(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func metadataFailure(ctx context.Context, sentinel, cause error) error {
	if err := ctx.Err(); err != nil {
		return errors.Join(sentinel, err)
	}
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(cause, err) {
			return errors.Join(sentinel, err)
		}
	}
	return sentinel
}
