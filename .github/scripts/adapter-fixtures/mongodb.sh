#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# @author Admilson B. F. Cossa
# Sourced by the adapter fixture driver. MongoDB Community Server is SSPLv1;
# this private loopback test instance uses no Enterprise or Atlas features.

mongodb_ready() {
  docker exec "$mongodb_container" mongosh "$mongodb_shell_uri" --quiet --eval \
    'quit(db.adminCommand({ping:1}).ok === 1 ? 0 : 1)' >/dev/null 2>&1
}

mongodb_primary() {
  docker exec "$mongodb_container" mongosh "$mongodb_shell_uri" --quiet --eval \
    "const h=db.hello(); quit(h.isWritablePrimary === true && h.setName === '$mongodb_replica' ? 0 : 1)" >/dev/null 2>&1
}

start_fixture() {
  # Official image's pinned linux/amd64 manifest; bundles mongosh. Both declared
  # image volumes are tmpfs, so no anonymous Docker volumes survive the run.
  local image='mongo:8.0.38@sha256:872223afd9b2ea8688ed47dad8abbc1eef89d8f2ef4c4a1bebfb448f09420ae2'
  mongodb_replica="gomigrate_${fixture_run//[^a-zA-Z0-9_]/_}"
  mongodb_shell_uri='mongodb://127.0.0.1:27017/?directConnection=true&serverSelectionTimeoutMS=3000&connectTimeoutMS=1000'
  start_container mongodb --platform linux/amd64 --memory 2g --cpus 2 --pids-limit 256 \
    --publish 127.0.0.1:27017:27017 \
    --tmpfs /data/db:rw,nosuid,nodev,size=1073741824 \
    --tmpfs /data/configdb:rw,nosuid,nodev,size=16777216 \
    "$image" --bind_ip_all --port 27017 --replSet "$mongodb_replica" \
    --wiredTigerCacheSizeGB 0.25 --oplogSize 128
  mongodb_container=$fixture_id
  wait_for 90 'MongoDB listener' mongodb_ready
  docker exec "$mongodb_container" mongosh "$mongodb_shell_uri" --quiet --eval \
    "const r=rs.initiate({_id:'$mongodb_replica',members:[{_id:0,host:'localhost:27017'}]}); quit(r.ok === 1 ? 0 : 1)"
  wait_for 90 'MongoDB writable replica-set primary' mongodb_primary
  docker exec "$mongodb_container" mongosh "$mongodb_shell_uri" --quiet --eval \
    "if(db.version() !== '8.0.38') quit(1); print(JSON.stringify({version:db.version(),set:db.hello().setName,primary:db.hello().isWritablePrimary}))"
  export GOMIGRATE_TEST_MONGODB="mongodb://127.0.0.1:27017/?replicaSet=$mongodb_replica&directConnection=true"
}

check_fixture() {
  check_package ./mongodb \
    TestRunnerNativeLifecycleAndReadOnlyPlan \
    TestRunnerNativeApprovalIsDatabaseBound \
    TestRunnerNativeConcurrentApprovalHasOneWinner \
    TestRunnerNativeWriteErrorsAbortEarlierWritesAndHistory \
    TestRunnerNativeCreateIndexesAndTargetedUpdate \
    TestRunnerNativeRejectsIncompatibleHistoryCollection \
    TestRunnerNativeLostCommitReplyIsOutcomeUnknown
  check_package ./internal/cli \
    TestMongoDBNativeCLIWorkflow \
    TestMongoDBNativeMCPOperatorWorkflow \
    TestMongoDBNativeCLIErrorPrivacy
}
