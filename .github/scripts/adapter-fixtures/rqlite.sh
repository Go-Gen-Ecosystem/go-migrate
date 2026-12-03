# SPDX-License-Identifier: Apache-2.0
# Official release artifact, also used by the retained local native proof.
start_fixture() {
  local archive=$fixture_dir/rqlite.tar.gz
  download_sha256 \
    https://github.com/rqlite/rqlite/releases/download/v10.8.1/rqlite-v10.8.1-linux-amd64.tar.gz \
    74071c12c41e7cbb83c844fcbcd2f1adde578bbb9549be0cf18c0a3616e8b4ea "$archive"
  mkdir "$fixture_dir/rqlite"
  tar -xzf "$archive" --strip-components=1 -C "$fixture_dir/rqlite"
  printf '%s  %s\n' d1af8af18248e75af0c0fcf443552f17037cb2a25dc2a8e46cd4c6169da570b6 \
    "$fixture_dir/rqlite/rqlited" | sha256sum --check --status
  start_process rqlite "$fixture_dir/rqlite/rqlited" \
    -http-addr 127.0.0.1:14001 -raft-addr 127.0.0.1:14002 \
    -node-id "$fixture_run" "$fixture_dir/rqlite-data"
  export GOMIGRATE_TEST_RQLITE_URL=http://127.0.0.1:14001
  wait_for 60 rqlite curl --fail --silent --max-time 2 "$GOMIGRATE_TEST_RQLITE_URL/readyz"
  export GOMIGRATE_TEST_RQLITE_DISPOSABLE=1 GOMIGRATE_TEST_RQLITE_RESTORE=1
}

check_fixture() {
  build_fixture_cli
  export GOMIGRATE_TEST_RQLITE_BINARY="$fixture_bin"
  # Restore tests require their individual exact selection and own the whole node.
  check_package ./rqlite TestCatalogNativeRoundTrip
  check_package ./rqlite TestTargetNativeRestoreGeneration
  check_package ./rqlite TestRunnerNativeRestoreApproval
  check_package ./rqlite TestNativeRestoreWriteWindow
  check_package ./rqlite TestCLINativeRestoreApproval
}
