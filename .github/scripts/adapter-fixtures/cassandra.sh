#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# @author Admilson B. F. Cossa

# Apache Cassandra 5.0.9, official Docker Hub linux/amd64 manifest, resolved and
# SHA256 checked from registry-1.docker.io/library/cassandra on 2026-12-03.
# Apache-2.0; no enterprise license, key or terms-acceptance switch.
# shellcheck source-path=SCRIPTDIR
# shellcheck source=cql-common.sh
source "$fixture_scripts/cql-common.sh"

start_fixture() {
  local image='cassandra@sha256:382facc92234327c9b0396372e068a82e57af3ecc6bc791175abb9f21df70ac9' node host jmx
  cql_first_host=127.0.0.71
  cql_second_host=127.0.0.72
  for node in 1 2; do
    host=$cql_first_host jmx=17199
    if [[ $node == 2 ]]; then host=$cql_second_host; jmx=17200; fi
    # Cassandra 5.0.9 unconditionally resets JMX_PORT in cassandra-env.sh;
    # Docker's entrypoint does not rewrite it. Patch this private container's
    # packaged config before its normal privilege-dropping entrypoint runs.
    # shellcheck disable=SC2016
    start_container "cassandra-$node" --platform linux/amd64 --network host --memory 2300m --cpus 2 \
      --tmpfs /var/lib/cassandra:rw,nosuid,nodev,size=1g \
      --env "CASSANDRA_CLUSTER_NAME=$fixture_run" --env CASSANDRA_DC=datacenter1 \
      --env CASSANDRA_NUM_TOKENS=16 \
      --env CASSANDRA_ENDPOINT_SNITCH=GossipingPropertyFileSnitch \
      --env "CASSANDRA_LISTEN_ADDRESS=$host" --env "CASSANDRA_BROADCAST_ADDRESS=$host" \
      --env "CASSANDRA_RPC_ADDRESS=$host" --env "CASSANDRA_BROADCAST_RPC_ADDRESS=$host" \
      --env "CASSANDRA_SEEDS=$cql_first_host" --env "GOMIGRATE_JMX_PORT=$jmx" --env LOCAL_JMX=yes \
      --env MAX_HEAP_SIZE=1G --env HEAP_NEWSIZE=256M --entrypoint /bin/bash "$image" -ec \
      'sed -i "s/^JMX_PORT=.*/JMX_PORT=$GOMIGRATE_JMX_PORT/" "$CASSANDRA_CONF/cassandra-env.sh"; exec /usr/local/bin/docker-entrypoint.sh cassandra -f'
    if [[ $node == 1 ]]; then cql_first_id=$fixture_id; else cql_second_id=$fixture_id; fi
    # Sequential bootstrap avoids both nodes racing seed discovery.
    wait_for 240 'Cassandra CQL listener' cql_listener_ready "$fixture_id" "$host"
  done
  cql_wait_peers
  export GOMIGRATE_TEST_CASSANDRA_HOSTS="$cql_first_host:9042,$cql_second_host:9042"
  export GOMIGRATE_TEST_CASSANDRA_DISPOSABLE=1
}

check_fixture() {
  check_package ./cassandra TestCassandraNativeFixtureGuard TestCassandraCatalogNativeTwoNodeSchema \
    TestCassandraRunnerNativeLifecycleAndApprovalTarget TestCassandraRunnerNativeSingleReplicaStillChecksBothNodes \
    TestCassandraRunnerNativeConcurrentClaims TestCassandraRunnerNativeRejectsReplacedTable \
    TestCassandraRunnerNativeRejectsMissingClientPeer TestCassandraRunnerNativeLostDDLResponseResumesWithoutReplay
  check_package ./internal/cli TestCassandraNativeCLIWorkflow TestCassandraNativeMCPOperatorRoundTrip
  check_subtest ./internal/cli TestNativeCQLWrongProductCannotBootstrap cassandra
}
