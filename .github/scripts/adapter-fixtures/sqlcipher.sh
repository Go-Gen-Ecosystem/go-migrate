# SPDX-License-Identifier: Apache-2.0
start_fixture() {
  local source=$fixture_dir/sqlcipher-source sdk=$fixture_dir/sqlcipher-sdk
  local revision=367f8d64f4252a7c1dd478a56ebe4b31c66b1867
  # Isolate public upstream fetches from host credentials, hooks and Git configuration.
  export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0
  git -c init.templateDir= init -q "$source"
  git -C "$source" -c core.hooksPath=/dev/null -c credential.helper= \
    fetch --quiet --no-tags --depth=1 https://github.com/sqlcipher/sqlcipher.git "$revision"
  git -C "$source" -c core.hooksPath=/dev/null checkout --quiet --detach FETCH_HEAD
  [[ $(git -C "$source" rev-parse HEAD) == "$revision" ]]
  git -C "$source" fsck --no-reflogs
  (
    cd "$source" || exit 1
    ./configure --prefix="$sdk" --with-tempstore=yes --disable-load-extension --disable-readline \
      --disable-tcl --dll-basename=libsqlcipher \
      CFLAGS='-O2 -fPIC -fstack-protector-strong -D_FORTIFY_SOURCE=2 -DSQLITE_HAS_CODEC -DSQLITE_EXTRA_INIT=sqlcipher_extra_init -DSQLITE_EXTRA_SHUTDOWN=sqlcipher_extra_shutdown -DSQLCIPHER_CRYPTO_OPENSSL' \
      LDFLAGS='-Wl,-z,relro,-z,now -lcrypto'
    make -j2 'libsqlite3.LIB=libsqlcipher.a'
    make 'libsqlite3.LIB=libsqlcipher.a' install
  ) > "$fixture_dir/sqlcipher-build.log" 2>&1
  mv "$sdk/bin/sqlite3" "$sdk/bin/sqlcipher"
  # mattn's external-ABI selector links -lsqlite3; only this private SDK supplies it.
  ln -s libsqlcipher.so "$sdk/lib/libsqlite3.so"
  ln -s libsqlcipher.a "$sdk/lib/libsqlite3.a"
  export CGO_ENABLED=1
  export CGO_CFLAGS="-I$sdk/include -DSQLITE_HAS_CODEC"
  export CGO_LDFLAGS="-L$sdk/lib -Wl,-rpath,$sdk/lib -lcrypto"
  export LD_LIBRARY_PATH="$sdk/lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
  export PKG_CONFIG_PATH="$sdk/lib/pkgconfig"
  [[ $("$sdk/bin/sqlcipher" :memory: 'PRAGMA cipher_version;') == '4.21.0 community' ]]
  fixture_go_flags=(-tags 'libsqlite3,sqlite_omit_load_extension')
  export GOMIGRATE_TEST_SQLCIPHER_NATIVE=1 GOMIGRATE_TEST_SQLCIPHER_SHELL="$sdk/bin/sqlcipher"
}

check_fixture() {
  check_package . TestSQLCipherNativeConformance TestSQLCipherNativeRefusesExistingPlaintext
  check_package ./sqlcipher TestNativeCipherPoolAndOfficialShell
  check_package ./internal/cli TestSQLCipherNativeCLIAndMCP
}
