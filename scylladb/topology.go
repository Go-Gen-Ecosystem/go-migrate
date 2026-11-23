// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package scylladb

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlname"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlroute"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
)

// ErrTopology means the complete ScyllaDB vnode target could not be observed.
// It never includes server errors, credentials or untrusted metadata values.
var ErrTopology = errors.New("cannot certify the ScyllaDB vnode target topology")

const (
	maxMembers      = 64
	maxTopologyRows = 1024
	localQuery      = "SELECT host_id, cluster_name, data_center, rack, release_version, schema_version, rpc_address, tokens FROM system.local WHERE key = 'local' LIMIT 2"
	peersQuery      = "SELECT host_id, data_center, rack, release_version, schema_version, rpc_address, tokens FROM system.peers LIMIT 65"
	versionQuery    = "SELECT version, build_id, build_mode FROM system.versions WHERE key = 'local' LIMIT 2"
	portQuery       = "SELECT name, value FROM system.config WHERE name IN ('native_transport_port', 'native_transport_port_ssl') LIMIT 3"
	groupQuery      = "SELECT key, value FROM system.scylla_local WHERE key = 'raft_group0_id' LIMIT 2"
	raftQuery       = "SELECT group_id, disposition, server_id, can_vote FROM system.raft_state WHERE group_id = ? LIMIT 65"
	topologyQuery   = "SELECT key, host_id, datacenter, rack, node_state, release_version, num_tokens, tokens, transition_state, topology_request, global_topology_request FROM system.topology WHERE key = 'topology' LIMIT 1025"
	keyspaceQuery   = "SELECT keyspace_name, durable_writes, replication FROM system_schema.keyspaces WHERE keyspace_name = ? LIMIT 2"
	tabletsQuery    = "SELECT keyspace_name, initial_tablets, storage_type, storage_options FROM system_schema.scylla_keyspaces WHERE keyspace_name = ? LIMIT 2"
)

// Member is one independently routed NORMAL data node and current Group0 voter.
// Version and BuildID identify ScyllaDB itself, not Cassandra's compatibility version.
type Member struct {
	ID, Address                           string
	Port                                  int
	DC, Rack, Version, BuildID, BuildMode string
	Tokens                                int
}

// Topology is an immutable, bracketed observation, not a membership lock or a
// linearizable Raft barrier. Concurrent topology/schema administrators must be
// serialized separately. Schema agreement is checked but its changing UUID is
// excluded from Identity so ordinary successful DDL preserves target identity.
type Topology struct {
	identity, keyspace string
	schema             string
	members            []Member
	rf                 int
}

// Identity returns the domain-separated physical target fingerprint.
func (t Topology) Identity() string { return t.identity }

// Keyspace returns the explicit case-sensitive application keyspace.
func (t Topology) Keyspace() string { return t.keyspace }

// ReplicationFactor returns the single-DC natural replica count.
func (t Topology) ReplicationFactor() int { return t.rf }

// Members returns an independent host-ID-ordered copy.
func (t Topology) Members() []Member { return slices.Clone(t.members) }

type route = cqlroute.Route

type topologyReader interface {
	routes() ([]route, error)
	rows(context.Context, string, string, ...any) ([]map[string]any, error)
}
type sessionReader struct{ session *gocql.Session }

func (r sessionReader) routes() ([]route, error) {
	if r.session == nil || r.session.Closed() {
		return nil, ErrTopology
	}
	hosts := r.session.GetHosts()
	if len(hosts) == 0 || len(hosts) > maxMembers {
		return nil, ErrTopology
	}
	out := make([]route, 0, len(hosts))
	for _, host := range hosts {
		if host == nil || !host.IsUp() {
			return nil, ErrTopology
		}
		id, ok := uuid(host.HostID())
		ip := host.ConnectAddress()
		if !ok || !usableIP(ip) {
			return nil, ErrTopology
		}
		out = append(out, route{ID: id, Address: ip.String(), Port: host.Port()})
	}
	return out, nil
}

func (r sessionReader) rows(ctx context.Context, host, query string, args ...any) ([]map[string]any, error) {
	limit := metadataRowLimit(query)
	iter := r.session.Query(query, args...).SetHostID(host).RetryPolicy(&gocql.SimpleRetryPolicy{NumRetries: 0}).SetSpeculativeExecutionPolicy(&gocql.NonSpeculativeExecution{}).PageSize(limit + 1).IterContext(ctx)
	var rows []map[string]any
	for {
		row := make(map[string]any)
		if !iter.MapScan(row) {
			break
		}
		if len(rows) >= limit {
			_ = iter.Close()
			return nil, ErrTopology
		}
		rows = append(rows, row)
	}
	if err := iter.Close(); err != nil {
		if ctx.Err() == nil && missingRuntimeTable(query, err) {
			return nil, errTableAbsent
		}
		return nil, topologyFailure(ctx, err)
	}
	return rows, nil
}

// InspectKeyspace observes each discovered host through an individually pinned
// query route. It supports ScyllaDB 6.2 release builds, vnode-only durable NTS
// keyspaces in one DC (RF 1..member count), and 1..64 NORMAL token-owning nodes
// which are exactly the current voting Group0 configuration. At most 1024
// topology rows (including retired members) are sampled. Partial discovery,
// tablets, transitions, joint configurations and unavailable evidence fail closed.
// All queries are read-only, have no retries/speculation and share a 30s bound.
func InspectKeyspace(ctx context.Context, session *gocql.Session, keyspace string) (Topology, error) {
	if session == nil {
		return Topology{}, migrate.ErrInvalidArgument
	}
	return inspectKeyspace(ctx, sessionReader{session}, keyspace)
}

func inspectKeyspace(ctx context.Context, reader topologyReader, keyspace string) (Topology, error) {
	if ctx == nil || reader == nil || !cqlname.ValidKeyspace(keyspace) {
		return Topology{}, migrate.ErrInvalidArgument
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return Topology{}, err
	}
	routes, err := reader.routes()
	if err != nil {
		return Topology{}, topologyFailure(ctx, err)
	}
	routes, err = normalizeRoutes(routes)
	if err != nil {
		return Topology{}, err
	}
	views := make([]observation, len(routes))
	for i, r := range routes {
		view, err := observe(ctx, reader, r, keyspace)
		if err != nil {
			return Topology{}, err
		}
		views[i] = view
	}
	first := views[0]
	assignedTokens := make(map[string]bool)
	for _, view := range views {
		for _, token := range view.local.tokenValues {
			if assignedTokens[token] {
				return Topology{}, ErrTopology
			}
			assignedTokens[token] = true
		}
	}
	for i, view := range views {
		if view.cluster != first.cluster || view.schema != first.schema || view.group != first.group || view.dc != first.dc || view.rf != first.rf || !reflect.DeepEqual(view.roster, first.roster) || !slices.Equal(view.voters, first.voters) {
			return Topology{}, ErrTopology
		}
		if len(view.peers) != len(routes)-1 || len(view.roster) != len(routes) || len(view.voters) != len(routes) {
			return Topology{}, ErrTopology
		}
		for j, other := range views {
			node, ok := view.roster[other.member.ID]
			if !ok || node.dc != other.member.DC || node.rack != other.member.Rack || node.tokens != other.member.Tokens || node.tokenHash != other.local.tokenHash || node.release != other.release || view.voters[j] != routes[j].ID {
				return Topology{}, ErrTopology
			}
			if i != j {
				peer, ok := view.peers[other.member.ID]
				if !ok || !reflect.DeepEqual(peer, other.local) {
					return Topology{}, ErrTopology
				}
			}
		}
	}
	// Re-read the complete observation on every coordinator; no initial sample
	// may be combined with changed membership, product, runtime schema or routes.
	for i, r := range routes {
		again, err := observe(ctx, reader, r, keyspace)
		if err != nil {
			return Topology{}, err
		}
		if !reflect.DeepEqual(views[i], again) {
			return Topology{}, ErrTopology
		}
	}
	again, err := reader.routes()
	if err != nil {
		return Topology{}, topologyFailure(ctx, err)
	}
	again, err = normalizeRoutes(again)
	if err != nil || !slices.Equal(routes, again) {
		return Topology{}, ErrTopology
	}
	if err := ctx.Err(); err != nil {
		return Topology{}, err
	}
	out := Topology{keyspace: keyspace, schema: first.schema, rf: first.rf, members: make([]Member, len(views))}
	fields := []string{"go-migrate/scylladb/vnode-target/v1", keyspace, first.cluster, first.group, first.dc, strconv.Itoa(first.rf), "durable=true"}
	for i, v := range views {
		out.members[i] = v.member
		m := v.member
		fields = append(fields, m.ID, m.Address, strconv.Itoa(m.Port), m.DC, m.Rack, m.Version, m.BuildID, m.BuildMode, strconv.Itoa(m.Tokens), v.local.tokenHash, v.release)
	}
	out.identity = fieldhash.Sum(fields...)
	return out, nil
}

type gossipNode struct {
	id, address, dc, rack, release, schema, tokenHash string
	tokenValues                                       []string
	tokens                                            int
}
type rosterNode struct {
	dc, rack, release, tokenHash string
	tokens                       int
}
type observation struct {
	member                              Member
	local                               gossipNode
	cluster, schema, group, dc, release string
	rf                                  int
	peers                               map[string]gossipNode
	roster                              map[string]rosterNode
	voters                              []string
}
