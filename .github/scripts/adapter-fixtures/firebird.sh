# SPDX-License-Identifier: Apache-2.0
start_fixture() {
  local archive=$fixture_dir/firebird.tar.gz unpack=$fixture_dir/firebird-unpack
  download_sha256 \
    https://github.com/FirebirdSQL/firebird/releases/download/v5.0.4/Firebird-5.0.4.1812-0-linux-x64.tar.gz \
    ab6a15a0258f38b022be496bb5e038c14e8628ce9acd0f9a06288a3baedd917b "$archive"
  mkdir "$unpack" "$fixture_dir/firebird-root" "$fixture_dir/firebird-locks" "$fixture_dir/firebird-data"
  tar -xzf "$archive" --strip-components=1 -C "$unpack"
  tar -xzf "$unpack/buildroot.tar.gz" -C "$fixture_dir/firebird-root"
  export FIREBIRD="$fixture_dir/firebird-root/opt/firebird"
  export FIREBIRD_LOCK="$fixture_dir/firebird-locks" FIREBIRD_TMP="$TMPDIR"
  export LD_LIBRARY_PATH="$FIREBIRD/lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
  local password
  password=$(openssl rand -hex 24)
  [[ ${GITHUB_ACTIONS:-} != true ]] || printf '::add-mask::%s\n' "$password"
  cat > "$FIREBIRD/firebird.conf" <<EOF
ServerMode = Super
RemoteBindAddress = 127.0.0.1
RemoteServicePort = 13050
RemoteAuxPort = 13051
DatabaseAccess = Restrict $fixture_dir/firebird-data
AuthServer = Srp256
AuthClient = Srp256
UserManager = Srp
WireCrypt = Required
WireCryptPlugin = ChaCha64, ChaCha
SecurityDatabase = $FIREBIRD/security5.fdb
EOF
  # Embedded local administration initializes only this private security database.
  "$FIREBIRD/bin/isql" -b -user SYSDBA "$FIREBIRD/security5.fdb" <<EOF
CREATE OR ALTER USER SYSDBA PASSWORD '$password' USING PLUGIN Srp;
COMMIT;
QUIT;
EOF
  local name filename escaped
  for name in primary secondary; do
    filename=$fixture_dir/firebird-data/$name.fdb
    escaped=${filename//\'/\'\'}
    "$FIREBIRD/bin/isql" -b -user SYSDBA <<EOF
CREATE DATABASE '$escaped' USER 'SYSDBA' PASSWORD '$password' DEFAULT CHARACTER SET UTF8;
QUIT;
EOF
  done
  start_process firebird "$FIREBIRD/bin/firebird" -d -e "$FIREBIRD" -el "$FIREBIRD_LOCK"
  # Remote isql readiness also verifies this run's password and exact private file.
  export ISC_USER=SYSDBA ISC_PASSWORD="$password"
  printf 'SELECT 1 FROM RDB$DATABASE;\nQUIT;\n' > "$fixture_dir/firebird-ready.sql"
  wait_for 60 firebird "$FIREBIRD/bin/isql" -b -i "$fixture_dir/firebird-ready.sql" \
    "127.0.0.1/13050:$fixture_dir/firebird-data/primary.fdb"
  unset ISC_USER ISC_PASSWORD
  local options='charset=UTF8&wire_crypt=required&auth_plugin_name=Srp256&auth_plugin_list=Srp256&wire_crypt_plugin=ChaCha64%2CChaCha'
  export GOMIGRATE_TEST_FIREBIRD_DSN="firebird://SYSDBA:$password@127.0.0.1:13050$fixture_dir/firebird-data/primary.fdb?$options"
  export GOMIGRATE_TEST_FIREBIRD_SECOND_DSN="firebird://SYSDBA:$password@127.0.0.1:13050$fixture_dir/firebird-data/secondary.fdb?$options"
  export GOMIGRATE_TEST_FIREBIRD_DISPOSABLE=1
}

check_fixture() {
  check_package ./firebird \
    TestFirebirdRunnerNativeRefusesExternalDrift TestFirebirdRunnerNativeRoundTripAndReceipts \
    TestFirebirdRunnerNativeConcurrentAndCrossDatabase TestFirebirdRunnerNativeReceiptAbsentBeforeCommit \
    TestFirebirdRunnerNativeExternalDDLAfterValidation TestFirebirdRunnerNativeCommittedThenDriverEOF \
    TestFirebirdRunnerNativeCanceledLockWaiter
  check_package ./internal/cli TestFirebirdNativeCLIWorkflow TestFirebirdNativeMCPOperatorRoundTrip
}
