#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# @author Admilson B. F. Cossa
# Sourced by the adapter fixture driver. Official Apache-2.0 common-static
# binary; two self-managed servers and one Keeper, never a Cloud substitute.

clickhouse_keeper_ready() {
  python3 -c 'import socket; s=socket.create_connection(("127.0.0.1",19181),3); s.settimeout(3); s.sendall(b"ruok"); assert s.recv(4,socket.MSG_WAITALL) == b"imok"; s.close()' \
    >/dev/null 2>&1
}

clickhouse_ready() {
  timeout 5 "$clickhouse_binary" client --host 127.0.0.1 --port "$1" \
    --connect_timeout 2 --receive_timeout 3 --send_timeout 3 \
    --query 'SELECT 1' --format TSV >/dev/null 2>&1
}

clickhouse_cluster_ready() {
  local count
  count=$(timeout 8 "$clickhouse_binary" client --host 127.0.0.1 --port 19001 \
    --connect_timeout 2 --receive_timeout 6 --send_timeout 3 \
    --query "SELECT count() FROM clusterAllReplicas('gomigrate_fixture',system.one) SETTINGS skip_unavailable_shards=0,max_execution_time=5" \
    --format TSV 2>/dev/null) || return 1
  [[ "$count" == 2 ]]
}

start_fixture() {
  local version=26.11.8.18 package="$fixture_dir/clickhouse.tgz"
  local sha512='73f3db3c848e83050304488a984efd292dc61d624db89fd675c2613172bc70d344db5ac53e8a86c5b2641ea120c93c510719399ce80fc7058bf464e18be5e7c3'
  curl --fail --silent --show-error --location --retry 2 --connect-timeout 10 --max-time 180 \
    --proto '=https' --proto-redir '=https' \
    --output "$package" "https://packages.clickhouse.com/tgz/stable/clickhouse-common-static-$version-amd64.tgz"
  printf '%s  %s\n' "$sha512" "$package" | sha512sum --check --status
  mkdir -p "$fixture_dir/runtime"
  tar --extract --gzip --file "$package" --directory "$fixture_dir/runtime" \
    --no-same-owner --no-same-permissions "clickhouse-common-static-$version/usr/bin/clickhouse"
  clickhouse_binary="$fixture_dir/runtime/clickhouse-common-static-$version/usr/bin/clickhouse"
  [[ "$("$clickhouse_binary" --version)" == *"$version"* ]]
  # Escape paths as XML text. No installed configuration or shared data is used.
  python3 - "$fixture_dir" <<'PY'
import pathlib, sys
from xml.sax.saxutils import escape
p = pathlib.Path(sys.argv[1])
def text(path):
    return escape(str(path))
k = p / "keeper"
k.mkdir()
(k / "config.xml").write_text(f"""<clickhouse>
<logger><level>information</level><log>{text(k)}/keeper.log</log><errorlog>{text(k)}/keeper.err.log</errorlog><size>10M</size><count>2</count></logger>
<listen_host>127.0.0.1</listen_host><max_connections>128</max_connections>
<keeper_server><tcp_port>19181</tcp_port><server_id>1</server_id>
<storage_path>{text(k)}/store</storage_path><log_storage_path>{text(k)}/log</log_storage_path><snapshot_storage_path>{text(k)}/snapshots</snapshot_storage_path>
<coordination_settings><operation_timeout_ms>10000</operation_timeout_ms><session_timeout_ms>30000</session_timeout_ms><raft_logs_level>warning</raft_logs_level></coordination_settings>
<raft_configuration><server><id>1</id><hostname>127.0.0.1</hostname><port>19234</port></server></raft_configuration>
</keeper_server><max_memory_usage_soft_limit>536870912</max_memory_usage_soft_limit></clickhouse>""")
for n in (1, 2):
    d = p / f"node{n}"
    d.mkdir()
    (d / "users.xml").write_text("""<clickhouse><profiles><default><max_threads>2</max_threads><max_memory_usage>536870912</max_memory_usage><keeper_map_strict_mode>1</keeper_map_strict_mode><distributed_ddl_task_timeout>30</distributed_ddl_task_timeout></default></profiles><users><default><password></password><networks><ip>127.0.0.1</ip></networks><profile>default</profile><quota>default</quota><access_management>1</access_management></default></users><quotas><default><interval><duration>3600</duration><queries>0</queries><errors>0</errors><result_rows>0</result_rows><read_rows>0</read_rows><execution_time>0</execution_time></interval></default></quotas></clickhouse>""")
    (d / "config.xml").write_text(f"""<clickhouse>
<logger><level>information</level><log>{text(d)}/server.log</log><errorlog>{text(d)}/server.err.log</errorlog><size>10M</size><count>2</count></logger>
<listen_host>127.0.0.1</listen_host><tcp_port>{19000+n}</tcp_port><http_port>{18122+n}</http_port><interserver_http_port>{19008+n}</interserver_http_port>
<path>{text(d)}/data/</path><tmp_path>{text(d)}/tmp/</tmp_path><user_files_path>{text(d)}/user_files/</user_files_path><format_schema_path>{text(d)}/format_schemas/</format_schema_path>
<users_config>{text(d)}/users.xml</users_config><default_profile>default</default_profile><default_database>default</default_database>
<max_server_memory_usage>1073741824</max_server_memory_usage><max_thread_pool_size>128</max_thread_pool_size>
<background_pool_size>4</background_pool_size><background_schedule_pool_size>4</background_schedule_pool_size><background_fetches_pool_size>2</background_fetches_pool_size><background_move_pool_size>2</background_move_pool_size><background_common_pool_size>2</background_common_pool_size><background_buffer_flush_schedule_pool_size>2</background_buffer_flush_schedule_pool_size><background_message_broker_schedule_pool_size>2</background_message_broker_schedule_pool_size><background_distributed_schedule_pool_size>2</background_distributed_schedule_pool_size>
<merge_tree><number_of_free_entries_in_pool_to_lower_max_size_of_merge>2</number_of_free_entries_in_pool_to_lower_max_size_of_merge><number_of_free_entries_in_pool_to_execute_mutation>2</number_of_free_entries_in_pool_to_execute_mutation><number_of_free_entries_in_pool_to_execute_optimize_entire_partition>2</number_of_free_entries_in_pool_to_execute_optimize_entire_partition></merge_tree>
<zookeeper><node><host>127.0.0.1</host><port>19181</port></node></zookeeper>
<keeper_map_path_prefix>/gomigrate_ci/keeper_map</keeper_map_path_prefix><distributed_ddl><path>/gomigrate_ci/task_queue/ddl</path><pool_size>2</pool_size></distributed_ddl>
<remote_servers><gomigrate_fixture><shard><replica><host>127.0.0.1</host><port>19001</port></replica></shard><shard><replica><host>127.0.0.1</host><port>19002</port></replica></shard></gomigrate_fixture></remote_servers>
<macros><shard>{n}</shard><replica>node{n}</replica></macros></clickhouse>""")
PY
  # Keep the registered foreground PID as the server PID; no watchdog fork.
  export CLICKHOUSE_WATCHDOG_ENABLE=0
  start_process keeper "$clickhouse_binary" keeper --config-file="$fixture_dir/keeper/config.xml"
  wait_for 60 'ClickHouse Keeper' clickhouse_keeper_ready
  start_process clickhouse1 "$clickhouse_binary" server --config-file="$fixture_dir/node1/config.xml"
  start_process clickhouse2 "$clickhouse_binary" server --config-file="$fixture_dir/node2/config.xml"
  wait_for 90 'ClickHouse node 1' clickhouse_ready 19001
  wait_for 90 'ClickHouse node 2' clickhouse_ready 19002
  wait_for 60 'ClickHouse two-node topology' clickhouse_cluster_ready
  local first second
  first=$("$clickhouse_binary" client --host 127.0.0.1 --port 19001 --query 'SELECT toString(serverUUID())' --format TSV)
  second=$("$clickhouse_binary" client --host 127.0.0.1 --port 19002 --query 'SELECT toString(serverUUID())' --format TSV)
  [[ "$first" =~ ^[a-f0-9-]{36}$ && "$second" =~ ^[a-f0-9-]{36}$ && "$first" != "$second" ]]
  printf 'ClickHouse %s: two distinct server UUIDs %s %s, one private Keeper.\n' "$version" "$first" "$second"
  export GOMIGRATE_TEST_CLICKHOUSE_NATIVE1=127.0.0.1:19001
  export GOMIGRATE_TEST_CLICKHOUSE_NATIVE2=127.0.0.1:19002
  export GOMIGRATE_TEST_CLICKHOUSE_CLUSTER=gomigrate_fixture
  export GOMIGRATE_TEST_CLICKHOUSE_USER=default
  export GOMIGRATE_TEST_CLICKHOUSE_PASSWORD=''
  export GOMIGRATE_TEST_CLICKHOUSE_DISPOSABLE=1
}

check_fixture() {
  check_package ./clickhouse \
    TestNativeClickHouseDDLEvidence \
    TestNativeClickHouseDDLEvidence/complete_exact_entry_and_public_CLI \
    TestNativeClickHouseDDLEvidence/missing_exact_entry_and_public_CLI \
    TestNativeClickHouseDDLEvidence/actual_cross-node_partial_failure \
    TestNativeClickHouseRunnerResumeInterruptedEvidence \
    TestNativeClickHouseRunnerLifecycle \
    TestNativeClickHouseRunnerRejectsOtherTarget \
    TestNativeClickHouseRunnerPartialFailureStaysDirty
  check_package ./internal/cli \
    TestClickHouseNativeMCPRejectsSelfApprovalBeforeOpeningTarget \
    TestClickHouseNativeCLIWorkflow \
    TestClickHouseNativeMCPOperatorWorkflow
}
