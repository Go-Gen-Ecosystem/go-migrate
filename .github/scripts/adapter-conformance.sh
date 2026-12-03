#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

engine=${1:-}
case "$engine" in
  mongodb|clickhouse|neo4j|cassandra|scylladb|cockroachdb|yugabytedb|cratedb|firebird|spanner-emulator|rqlite|sqlcipher|ql) ;;
  *) printf 'Unknown adapter fixture.\n' >&2; exit 2 ;;
esac
fixture_sha=${GOMIGRATE_NATIVE_SOURCE_SHA:?Missing source SHA}
[[ $fixture_sha =~ ^[0-9a-f]{40}$ && $(git rev-parse HEAD) == "$fixture_sha" ]]
[[ -z $(git status --porcelain --untracked-files=all) ]] || { echo 'Native fixture needs a clean committed source.' >&2; exit 1; }
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
fixture_scripts=$scripts/adapter-fixtures
# shellcheck source=adapter-lifecycle.sh
source "$scripts/adapter-lifecycle.sh"
register_fixture "$engine"

export GOWORK=off GOTOOLCHAIN=local TMPDIR="$fixture_dir/tmp" GOTMPDIR="$fixture_dir/tmp"
mkdir "$TMPDIR"
fixture_bin=$fixture_dir/gomigrate
fixture_check=$fixture_dir/nativecheck
fixture_go_flags=()
verified_selections=0
go build -trimpath -o "$fixture_check" ./internal/nativecheck

build_fixture_cli() {
  go build -trimpath -buildvcs=true "${fixture_go_flags[@]}" -o "$fixture_bin" ./cmd/gomigrate
  local info
  info=$(go version -m "$fixture_bin")
  grep -Fq "vcs.revision=$fixture_sha" <<<"$info" && grep -Fq 'vcs.modified=false' <<<"$info"
}

run_selection() {
  local pkg=$1 selector=$2
  shift 2
  go test -json -race -count=1 -p=1 -timeout=12m "${fixture_go_flags[@]}" -run "$selector" "$pkg" 2>&1 |
    "$fixture_check" package "$pkg" "$@" || return 1
  verified_selections=$((verified_selections + 1))
}

check_package() {
  local pkg=$1 selector
  shift
  (( $# > 0 )) || return 2
  local name parent
  local -a parents=()
  local -A selected=()
  for name in "$@"; do
    [[ $name =~ ^Test[A-Za-z0-9_]+(/[A-Za-z0-9_-]+)*$ ]] || return 2
    parent=${name%%/*}
    if [[ ! -v selected[$parent] ]]; then
      selected[$parent]=1
      parents+=("$parent")
    fi
  done
  selector="^${parents[0]}\$"
  if (( ${#parents[@]} > 1 )); then
    selector=$(IFS='|'; echo "^(${parents[*]})\$")
  fi
  run_selection "$pkg" "$selector" "$@"
}

check_subtest() {
  local pkg=$1 parent=$2 child=$3
  [[ $parent =~ ^Test[A-Za-z0-9_]+$ && $child =~ ^[A-Za-z0-9_-]+$ ]] || return 2
  run_selection "$pkg" "^${parent}\$/^${child}\$" "$parent" "$parent/$child"
}

# shellcheck source=/dev/null
source "$fixture_scripts/$engine.sh"
start_fixture
check_fixture
(( verified_selections > 0 )) || { echo 'No native test selections were verified.' >&2; exit 1; }
printf 'Passed native %s tests at %s (%d verified Go test selections).\n' "$engine" "$fixture_sha" "$verified_selections"
