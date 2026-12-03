#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# @author Admilson B. F. Cossa

# Official 2026.1.3.0-b100 linux/amd64 manifest from the retained verified native
# fixture. Apache-2.0 server; single-node API conformance, not RF3 failover proof.
yugabyte_ready() {
  # yugabyted binds PGSQL to its container hostname, rather than loopback.
  # The host-facing tests still use only the published numeric loopback port.
  # shellcheck disable=SC2016
  timeout 10 docker exec "$yugabyte_id" /bin/bash -c \
    'exec /home/yugabyte/bin/ysqlsh -h "$(hostname)" -p 5433 -U yugabyte -d yugabyte -Atqc "SELECT 1"' >/dev/null 2>&1
}

start_fixture() {
  # The server's default write rejection reserve is 3 GiB. This sparse tmpfs
  # ceiling leaves that reserve intact; the existing 4 GiB cgroup still caps
  # total resident memory, including tmpfs pages. No disk guard is disabled.
  start_container yugabyte --platform linux/amd64 --memory 4g --cpus 2 \
    --publish 127.0.0.1:15433:5433 \
    --tmpfs /mnt/disk0:rw,nosuid,nodev,size=8g,mode=1777 \
    --tmpfs /mnt/disk1:rw,nosuid,nodev,size=1m,mode=1777 \
    yugabytedb/yugabyte@sha256:3d2c008625dbbe06879f96452d22afd39806d80bbcdedaa6364c2a5ae8893469 \
    bin/yugabyted start --base_dir=/mnt/disk0/yb --daemon=false \
    --master_flags=callhome_enabled=false,memory_limit_hard_bytes=536870912 \
    --tserver_flags=callhome_enabled=false,memory_limit_hard_bytes=1610612736
  yugabyte_id=$fixture_id
  wait_for 300 'YugabyteDB YSQL' yugabyte_ready
  export GOMIGRATE_TEST_YUGABYTE_DSN='postgresql://yugabyte@127.0.0.1:15433/yugabyte?sslmode=disable'
  export GOMIGRATE_TEST_YUGABYTE_DISPOSABLE=1
}

check_fixture() {
  check_package ./yugabytedb TestYugabyteCatalogNative TestYSQLNativeRunnerLifecycleAndTargetApproval \
    TestYSQLNativeRunnerRefusesChangedOwnershipOrShape TestYSQLNativeRunnerConcurrentOperators \
    TestYSQLNativeRejectsBorrowedTransaction TestYSQLNativeReconcileLostDDLReplies TestYSQLNativeIncompleteDispatchStaysPending
  check_package ./internal/cli TestYugabyteNativeCLIWorkflow TestYugabyteNativeMCPOperatorRoundTrip TestYugabyteNativeCLISourceFreeDirtyRecovery
}
