#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# @author Admilson B. F. Cossa

# Both advertised peers must be directly reachable at the shared CQL port.
# Host networking is confined by each daemon's numeric loopback configuration;
# port publishing alone would leave discovery advertising bridge addresses.
cql_peer_ready() {
  local id=$1 host=$2 peer=$3 result
  result=$(timeout 15 docker exec "$id" cqlsh "$host" 9042 -e 'SELECT peer FROM system.peers;' 2>/dev/null) || return 1
  grep -Fq "$peer" <<<"$result"
}

cql_listener_ready() {
  timeout 15 docker exec "$1" cqlsh "$2" 9042 -e 'SELECT release_version FROM system.local;'
}

cql_wait_peers() {
  wait_for 300 'first CQL peer discovery' cql_peer_ready "$cql_first_id" "$cql_first_host" "$cql_second_host"
  wait_for 300 'second CQL peer discovery' cql_peer_ready "$cql_second_id" "$cql_second_host" "$cql_first_host"
}
