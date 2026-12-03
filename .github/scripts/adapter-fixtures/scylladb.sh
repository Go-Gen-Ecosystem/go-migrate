#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# @author Admilson B. F. Cossa

# Historical ScyllaDB Open Source 6.2.3 (AGPL-3.0), intentionally not a newer
# source-available/enterprise image. Official linux/amd64 manifest and config
# label 6.2.3-0.20250119.bff9ddde1283 match the retained native fixture evidence.
# shellcheck source-path=SCRIPTDIR
# shellcheck source=cql-common.sh
source "$fixture_scripts/cql-common.sh"

start_fixture() {
  local image='scylladb/scylla@sha256:2366233080ba65622b9ed1b4588709141c4456efdf923809f012b3711b513006' node host config
  cql_first_host=127.0.0.71
  cql_second_host=127.0.0.72
  # Do not inherit a packaged DC spelling: native tests require exactly this.
  printf 'dc=datacenter1\nrack=rack1\nprefer_local=true\n' >"$fixture_dir/scylla-rackdc.properties"
  for node in 1 2; do
    host=$cql_first_host
    if [[ $node == 2 ]]; then host=$cql_second_host; fi
    config="$fixture_dir/scylla-$node.yaml"
    cat >"$config" <<EOF
cluster_name: '$fixture_run'
listen_address: $host
broadcast_address: $host
rpc_address: $host
broadcast_rpc_address: $host
native_transport_port: 9042
api_address: $host
api_port: 10000
prometheus_address: $host
prometheus_port: 9180
endpoint_snitch: GossipingPropertyFileSnitch
# Match the shipped 6.2 configuration: native tests explicitly disable tablets
# per application keyspace, and independently prove tablet targets are refused.
enable_tablets: true
num_tokens: 16
commitlog_sync: periodic
commitlog_sync_period_in_ms: 10000
seed_provider:
  - class_name: org.apache.cassandra.locator.SimpleSeedProvider
    parameters:
      - seeds: '$cql_first_host'
data_file_directories: ['/var/lib/scylla/data']
commitlog_directory: /var/lib/scylla/commitlog
hints_directory: /var/lib/scylla/hints
view_hints_directory: /var/lib/scylla/view_hints
EOF
    # Launch only the foreground server: no Docker supervisor, SSH or JMX
    # helper may bind another listener on the shared host network.
    start_container "scylla-$node" --platform linux/amd64 --network host --memory 2300m --cpus 2 \
      --env SCYLLA_CONF=/etc/scylla \
      --tmpfs /var/lib/scylla:rw,nosuid,nodev,size=1g \
      --mount "type=bind,src=$config,dst=/etc/scylla/fixture.yaml,readonly" \
      --mount "type=bind,src=$fixture_dir/scylla-rackdc.properties,dst=/etc/scylla/cassandra-rackdc.properties,readonly" \
      --entrypoint /usr/bin/scylla "$image" --options-file /etc/scylla/fixture.yaml \
      --developer-mode=1 --overprovisioned --smp 1 --memory 1536M --reserve-memory 256M
    if [[ $node == 1 ]]; then cql_first_id=$fixture_id; else cql_second_id=$fixture_id; fi
    wait_for 240 'Scylla CQL listener' cql_listener_ready "$fixture_id" "$host"
  done
  cql_wait_peers
  export GOMIGRATE_TEST_SCYLLA_HOSTS="$cql_first_host:9042,$cql_second_host:9042"
  export GOMIGRATE_TEST_SCYLLA_DISPOSABLE=1
}

check_fixture() {
  check_package ./scylladb TestScyllaCatalogNativeGrammar TestScyllaNativeInspectKeyspace \
    TestScyllaRunnerNativeLifecycleAndApprovalTarget TestScyllaRunnerNativeRefusesDriftAndReplacement \
    TestScyllaRunnerNativeConcurrentClaims TestScyllaRunnerNativeLostDDLRepliesResumeWithoutReplay \
    TestScyllaRunnerNativeClaimWithoutDispatchRemainsDirty
  check_package ./internal/cli TestScyllaNativeCLIWorkflow TestScyllaNativeMCPOperatorRoundTrip TestScyllaNativeCLISourceFreeRecovery
  check_subtest ./internal/cli TestNativeCQLWrongProductCannotBootstrap scylladb
}
