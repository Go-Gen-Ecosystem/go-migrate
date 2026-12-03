#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# @author Admilson B. F. Cossa
# Sourced by the adapter fixture driver. Neo4j Community is GPLv3; no Enterprise
# license acceptance, plugins, cloud service or separately installed JDK needed.

neo4j_ready() {
  timeout 10 docker exec --env "NEO4J_PASSWORD=$neo4j_password" "$neo4j_container" \
    cypher-shell --address bolt://127.0.0.1:7687 --username neo4j \
    'RETURN 1' >/dev/null 2>&1 || return 1
  local response
  response=$(curl --fail --silent --max-time 5 --user "neo4j:$neo4j_password" \
    --header 'Content-Type: application/json' \
    --data '{"statements":[{"statement":"CALL dbms.components() YIELD versions,edition RETURN versions[0],edition"}]}' \
    http://127.0.0.1:7474/db/neo4j/tx/commit) || return 1
  python3 -c 'import json,sys; r=json.load(sys.stdin); assert not r["errors"]; assert r["results"][0]["data"][0]["row"] == ["5.26.34", "community"]' \
    <<< "$response" >/dev/null 2>&1
}

start_fixture() {
  # Official Community 5.26 LTS image, pinned to its linux/amd64 manifest. The
  # bundled Java and transitive dependencies are fixed by this digest.
  local image='neo4j:5.26.34-community@sha256:4285d349226550b34f8d77b59e216bd76ec3069a190b094ca7fdf00d7522856f'
  neo4j_password=$(openssl rand -hex 24)
  if [[ ${GITHUB_ACTIONS:-false} == true ]]; then printf '::add-mask::%s\n' "$neo4j_password"; fi
  start_container neo4j --platform linux/amd64 --memory 2560m --cpus 2 --pids-limit 512 \
    --publish 127.0.0.1:7474:7474 --publish 127.0.0.1:7687:7687 \
    --tmpfs /data:rw,nosuid,nodev,size=1073741824 \
    --tmpfs /logs:rw,nosuid,nodev,size=67108864 \
    --env "NEO4J_AUTH=neo4j/$neo4j_password" \
    --env NEO4J_server_memory_heap_initial__size=256m \
    --env NEO4J_server_memory_heap_max__size=512m \
    --env NEO4J_server_memory_pagecache_size=128m \
    --env 'NEO4J_server_jvm_additional=-XX:ActiveProcessorCount=2' \
    "$image"
  neo4j_container=$fixture_id
  wait_for 120 'Neo4j authenticated Bolt' neo4j_ready
  docker exec --env "NEO4J_PASSWORD=$neo4j_password" "$neo4j_container" \
    cypher-shell --address bolt://127.0.0.1:7687 --username neo4j \
    'CALL dbms.components() YIELD versions,edition RETURN versions,edition'
  export GOMIGRATE_TEST_NEO4J_HTTP=http://127.0.0.1:7474
  export GOMIGRATE_TEST_NEO4J_BOLT=bolt://127.0.0.1:7687
  export GOMIGRATE_TEST_NEO4J_USER=neo4j
  export GOMIGRATE_TEST_NEO4J_PASSWORD=$neo4j_password
  export GOMIGRATE_TEST_NEO4J_DISPOSABLE=1
}

check_fixture() {
  check_package ./neo4j \
    TestNativeNeo4jCommunityCatalogSchemaGrammar \
    TestNativeNeo4jRunnerLifecycle \
    TestNativeNeo4jRunnerRejectsCrossPlanAndSchemaDrift \
    TestNativeNeo4jRunnerConcurrentClients \
    TestNativeNeo4jRunnerLostCommitReplyResumesDirect \
    TestNativeNeo4jRunnerLostCommitReplyResumesDirect/create_unique \
    TestNativeNeo4jRunnerLostCommitReplyResumesDirect/drop_unique \
    TestNativeNeo4jRunnerUncommittedTransportLossRemainsDirty \
    TestNativeNeo4jCancelClaimFencesLiveOriginal \
    TestNativeNeo4jCancelClaimRefusesCommittedOriginal \
    TestNativeNeo4jCancelClaimLostReplyResumesDirect
  check_package ./internal/cli \
    TestNeo4jNativeMCPRejectsSelfApprovalBeforeOpeningTarget \
    TestNeo4jNativeCLIWorkflow \
    TestNeo4jNativeCLIDirtyClaimCancellationWithoutCatalog \
    TestNeo4jNativeMCPOperatorWorkflow
}
