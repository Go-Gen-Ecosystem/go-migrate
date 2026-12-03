#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# @author Admilson B. F. Cossa

# Official Docker Library crate:6.5.0 linux/amd64 manifest, registry-verified
# 2026-12-03. Same server version as the signed native fixture receipt; Apache-2.0.
crate_ready() {
  curl --fail --silent --show-error --max-time 3 http://127.0.0.1:14200/ >/dev/null 2>&1
}

start_fixture() {
  start_container crate --platform linux/amd64 --memory 2g --cpus 2 \
    --publish 127.0.0.1:14200:14200 --publish 127.0.0.1:15432:15432 \
    --env CRATE_HEAP_SIZE=768m --tmpfs /data:rw,nosuid,nodev,size=1g,mode=1777 \
    crate@sha256:b185da3e879e2c61ebde72df7b0eccbea9a4717ec1b2680b2c54bced19d1aa1c \
    crate -Cdiscovery.type=single-node -Cnetwork.host=0.0.0.0 \
    -Chttp.port=14200 -Cpsql.port=15432 -Ctransport.tcp.port=14300
  wait_for 180 'CrateDB HTTP' crate_ready
  export GOMIGRATE_TEST_CRATEDB_DSN='postgresql://crate@127.0.0.1:15432/doc?sslmode=disable'
  export GOMIGRATE_TEST_CRATEDB_DISPOSABLE=1
}

check_fixture() {
  check_package ./cratedb TestCrateCatalogNative TestCrateNativeEvidenceRefreshesShowOnLongLivedReader \
    TestCrateNativeEvidenceDistinguishesRecreatedTable TestCrateNativeEvidenceCannotCertifyHiddenTableAbsent \
    TestCrateNativeRunnerLifecycleAndApproval TestCrateNativeRunnerConcurrentPhysicalSessions \
    TestCrateNativeRunnerRefusesCopiedMarkerIncarnation TestCrateNativeRunnerRefusesCopiedCoordinatorIncarnation \
    TestCrateNativeRunnerRefusesCoordinatorDurabilityDrift TestCrateNativeRunnerSourceFreeLostReplyRecovery
  check_package ./internal/cli TestCrateNativeCLIMCPOperatorRoundTrip TestCrateNativeCLISourceFreeDirtyRecovery
}
