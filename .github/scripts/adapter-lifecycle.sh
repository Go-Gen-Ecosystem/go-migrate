# SPDX-License-Identifier: Apache-2.0
# Sourced by adapter-conformance.sh on an isolated Linux host.

register_fixture() {
  umask 077
  fixture_parent=$(cd "${RUNNER_TEMP:-${TMPDIR:-/tmp}}" && pwd -P)
  fixture_dir=$(mktemp -d "$fixture_parent/gomigrate-$1.XXXXXXXX")
  fixture_run=${fixture_dir##*/}
  fixture_containers=()
  fixture_pids=()
  fixture_ticks=()
  printf '%s\n' "$fixture_run" > "$fixture_dir/.owner"
  trap retire_fixture EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  printf 'project=go-migrate owner=adapter-ci run=%s directory=%s termination=test-exit-or-signal\n' "$fixture_run" "$fixture_dir"
}

start_container() {
  local name=$fixture_run-$1 mounts
  shift
  fixture_containers+=("$name")
  fixture_id=$(docker create --name "$name" --label project=go-migrate --label owner=adapter-ci --label "run=$fixture_run" "$@")
  printf 'Registered container %s, image %s\n' "$fixture_id" "$(docker inspect -f '{{.Image}}' "$fixture_id")"
  mounts=$(docker inspect -f '{{range .Mounts}}{{println .Type}}{{end}}' "$fixture_id")
  if grep -qx volume <<<"$mounts"; then
    printf 'Unexpected Docker volume for %s; preserving volumes.\n' "$fixture_id" >&2
    return 1
  fi
  docker start "$fixture_id" >/dev/null
}

process_ticks() {
  local stat
  IFS= read -r stat < "/proc/$1/stat" || return 1
  # Linux comm is parenthesized and may contain spaces. The suffix starts at field 3.
  stat=${stat##*) }
  local -a fields
  read -r -a fields <<<"$stat"
  printf '%s' "${fields[19]}"
}

start_process() {
  local name=$1 ticks
  shift
  "$@" >"$fixture_dir/$name.log" 2>&1 &
  fixture_pid=$!
  ticks=$(process_ticks "$fixture_pid") || { wait "$fixture_pid" || true; return 1; }
  fixture_pids+=("$fixture_pid")
  fixture_ticks+=("$ticks")
  printf 'Registered process %s PID %s start ticks %s.\n' "$name" "$fixture_pid" "$ticks"
}

wait_for() {
  local deadline=$((SECONDS + $1)) label=$2
  shift 2
  until "$@" >/dev/null 2>&1; do
    if (( SECONDS >= deadline )); then printf 'Timed out waiting for %s.\n' "$label" >&2; return 1; fi
    sleep 1
  done
}

download_sha256() {
  local url=$1 digest=$2 output=$3
  [[ $url == https://* && $digest =~ ^[a-f0-9]{64}$ ]] || return 2
  curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' --retry 2 --connect-timeout 15 --max-time 600 -o "$output" "$url"
  printf '%s  %s\n' "$digest" "$output" | sha256sum --check --status
}

stop_owned_process() {
  local pid=$1 ticks=$2
  [[ -e /proc/$pid/stat ]] || return 0
  [[ $(process_ticks "$pid") == "$ticks" ]] || return 1
  kill -TERM "$pid" 2>/dev/null || [[ ! -e /proc/$pid/stat ]] || return 1
  local end=$((SECONDS + 20))
  while [[ -e /proc/$pid/stat ]] && (( SECONDS < end )); do sleep 0.2; done
  if [[ -e /proc/$pid/stat ]]; then
    [[ $(process_ticks "$pid") == "$ticks" ]] || return 1
    kill -KILL "$pid" || return 1
  fi
  wait "$pid" 2>/dev/null || true
  [[ ! -e /proc/$pid/stat ]]
}

stop_owned_container() {
  local name=$1 info id project owner run
  info=$(docker container ls -aq --no-trunc --filter "name=^/${name}$") || return 1
  [[ -n $info ]] || return 0
  info=$(docker inspect -f '{{.Id}} {{index .Config.Labels "project"}} {{index .Config.Labels "owner"}} {{index .Config.Labels "run"}}' "$info") || return 1
  read -r id project owner run <<<"$info"
  [[ $id =~ ^[0-9a-f]{64}$ && $project == go-migrate && $owner == adapter-ci && $run == "$fixture_run" ]] || return 1
  if [[ $(docker inspect -f '{{.State.Running}}' "$id") == true ]]; then
    docker stop --timeout 20 "$id" >/dev/null || return 1
  fi
  local bytes
  bytes=$(docker inspect --size -f '{{.SizeRw}}' "$id") || return 1
  docker rm "$id" >/dev/null || return 1
  printf 'Removed container %s, writable layer %s bytes.\n' "$id" "$bytes"
}

retire_fixture() {
  local result=$? cleanup_failed=0 i bytes
  trap - EXIT INT TERM
  set +e
  printf 'Tests ended. Retiring resources registered to %s.\n' "$fixture_run"
  for ((i=${#fixture_pids[@]}-1; i>=0; i--)); do
    stop_owned_process "${fixture_pids[i]}" "${fixture_ticks[i]}" || cleanup_failed=1
  done
  for ((i=${#fixture_containers[@]}-1; i>=0; i--)); do
    stop_owned_container "${fixture_containers[i]}" || cleanup_failed=1
  done
  if (( cleanup_failed )) || [[ $fixture_dir != "$fixture_parent/$fixture_run" || -L $fixture_dir || $(realpath "$fixture_dir") != "$fixture_dir" || $(cat "$fixture_dir/.owner") != "$fixture_run" ]]; then
    printf 'Could not confirm exclusive cleanup. Retained %s.\n' "$fixture_dir" >&2
    exit 1
  fi
  bytes=$(du -s -B1 "$fixture_dir" | cut -f1)
  rm -rf --one-file-system -- "$fixture_dir" || exit 1
  [[ ! -e $fixture_dir ]] || exit 1
  printf 'Removed owned directory, %s allocated filesystem bytes.\n' "$bytes"
  exit "$result"
}
