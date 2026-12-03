# SPDX-License-Identifier: Apache-2.0
# Official 1.5.59 linux/amd64 manifest; no declared Docker volumes.
start_fixture() {
  start_container spanner --platform linux/amd64 --publish 127.0.0.1::9020 \
    --tmpfs /tmp:rw,nosuid,nodev,size=256m \
    gcr.io/cloud-spanner-emulator/emulator@sha256:f9212d99a52ee9bf39b6e4b397eab09b90d87327dca7a985110801456b40dc9d
  local address
  address=$(docker port "$fixture_id" 9020/tcp)
  [[ $address =~ ^127\.0\.0\.1:[0-9]+$ ]]
  export GOMIGRATE_TEST_SPANNER_ENDPOINT=http://$address
  local project=projects/gomigrate-ci instance=projects/gomigrate-ci/instances/fixture
  wait_for 90 spanner-emulator curl --fail --silent --max-time 2 \
    "$GOMIGRATE_TEST_SPANNER_ENDPOINT/v1/$project/instanceConfigs"
  # Only in-memory emulator resources, owned by the registered container.
  curl --fail --silent --show-error --max-time 30 \
    -H 'Content-Type: application/json' -d \
    '{"instanceId":"fixture","instance":{"config":"projects/gomigrate-ci/instanceConfigs/emulator-config","displayName":"go-migrate CI","nodeCount":1}}' \
    "$GOMIGRATE_TEST_SPANNER_ENDPOINT/v1/$project/instances" > "$fixture_dir/spanner-instance.json"
  wait_for 30 'Spanner instance READY' spanner_resource_ready "$instance"
  local name
  for name in catalog runner cli; do
    curl --fail --silent --show-error --max-time 30 \
      -H 'Content-Type: application/json' \
      -d "{\"createStatement\":\"CREATE DATABASE $name\",\"databaseDialect\":\"GOOGLE_STANDARD_SQL\"}" \
      "$GOMIGRATE_TEST_SPANNER_ENDPOINT/v1/$instance/databases" > "$fixture_dir/spanner-$name.json"
    wait_for 30 "Spanner $name database READY" spanner_resource_ready "$instance/databases/$name"
  done
  export GOMIGRATE_TEST_SPANNER_DATABASE=$instance/databases/catalog
  export GOMIGRATE_TEST_SPANNER_RUNNER_DATABASE=$instance/databases/runner
  export GOMIGRATE_TEST_SPANNER_CLI_DATABASE=$instance/databases/cli
  export GOMIGRATE_TEST_SPANNER_DISPOSABLE=1
}

spanner_resource_ready() {
  curl --fail --silent --show-error --max-time 2 \
    "$GOMIGRATE_TEST_SPANNER_ENDPOINT/v1/$1" | python3 -c \
    'import json,sys; sys.exit(0 if json.load(sys.stdin).get("state") == "READY" else 1)'
}

check_fixture() {
  check_package ./spanner \
    TestSpannerCatalogNativeAuthoredAndCanonicalSchema \
    TestSpannerNativeInspectLostDDLResponse \
    TestSpannerRunnerNativeMarkedLifecycleAndBoundApprovals \
    TestSpannerRunnerNativePreservedInstallationRemainsIrreversible \
    TestSpannerRunnerNativeLostSuccessfulRepliesRecoverSourceFree \
    TestSpannerRunnerNativeClaimExistsBeforeDispatchAndMissingOperationStaysDirty \
    TestSpannerRunnerNativeConcurrentOperatorsHaveOneClaimAndDispatch \
    TestSpannerRunnerNativeMarkerAndSchemaDriftNeverDispatchDrop
  check_package ./internal/cli \
    TestSpannerNativeCLIWorkflow TestSpannerNativeCLIPreservedBoundary \
    TestSpannerNativeMCPStdioOperatorGrants TestSpannerNativeCLISourceFreeLostReplyRecovery
}
