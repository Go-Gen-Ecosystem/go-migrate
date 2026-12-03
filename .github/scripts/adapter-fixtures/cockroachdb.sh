#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# @author Admilson B. F. Cossa

# Official 25.4.21 archive/checksum also retained in cockroach-retirement-proof.json.
# The vendor permits single-node non-production developer tests without a key.
# This script neither accepts terms, requests a trial nor provisions a license.
cockroach_ready() {
  timeout 10 "$cockroach_bin" sql --certs-dir "$fixture_dir/certs" --host 127.0.0.1:16257 \
    --execute 'SELECT 1' >/dev/null 2>&1
}

start_fixture() {
  local archive="$fixture_dir/cockroach.tgz"
  download_sha256 https://binaries.cockroachdb.com/cockroach-v25.4.21.linux-amd64.tgz \
    4c161af22c90275cbf65c15eecac935ed6536776bcc5152efd446e5b290966cc "$archive"
  tar -xzf "$archive" -C "$fixture_dir"
  cockroach_bin="$fixture_dir/cockroach-v25.4.21.linux-amd64/cockroach"
  mkdir "$fixture_dir/certs"
  "$cockroach_bin" cert create-ca --certs-dir "$fixture_dir/certs" --ca-key "$fixture_dir/ca.key"
  "$cockroach_bin" cert create-node 127.0.0.1 localhost --certs-dir "$fixture_dir/certs" --ca-key "$fixture_dir/ca.key"
  "$cockroach_bin" cert create-client root --certs-dir "$fixture_dir/certs" --ca-key "$fixture_dir/ca.key"
  export COCKROACH_SKIP_ENABLING_DIAGNOSTIC_REPORTING=true
  export COCKROACH_UPDATE_CHECK_URL=http://127.0.0.1:9/disabled
  export COCKROACH_USAGE_REPORT_URL=http://127.0.0.1:9/disabled
  start_process cockroachdb "$cockroach_bin" start-single-node \
    --certs-dir "$fixture_dir/certs" --listen-addr 127.0.0.1:16257 --http-addr 127.0.0.1:18080 \
    --store "$fixture_dir/store" --cache 128MiB --max-sql-memory 128MiB
  wait_for 120 'CockroachDB authenticated TLS SQL' cockroach_ready
  export GOMIGRATE_TEST_COCKROACH_DSN="postgresql://root@127.0.0.1:16257/defaultdb?sslmode=verify-full&sslrootcert=$fixture_dir/certs/ca.crt&sslcert=$fixture_dir/certs/client.root.crt&sslkey=$fixture_dir/certs/client.root.key"
}

check_fixture() {
  check_package ./cockroachdb TestCockroachCatalogNativeSchemaAndSerializableCreate \
    TestCockroachRunnerNativeLifecycleAndApprovalABA TestCockroachRunnerNativeConcurrentExecutorsAndCrossTarget \
    TestCockroachRunnerNativeRefusesPhysicalDrift TestCockroachRunnerNativeCommittedDriverErrorResumesWithoutReplay \
    TestCockroachRunnerNativeCancellationFencesDelayedExecutor TestCockroachRunnerNativeSourceFreeCancellation
  check_package ./internal/cli TestCockroachNativeCLIWorkflow TestCockroachNativeCLISourceFreeDirtyRecovery TestCockroachNativeMCPOperatorRoundTrip
}
