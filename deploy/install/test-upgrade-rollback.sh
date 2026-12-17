#!/usr/bin/env bash
# 运行安装器的升级和数据库逻辑。只替换下载、服务管理及健康探针，所有数据均在临时目录。
set -euo pipefail
umask 077
script=$(realpath "${1:-$(dirname "$0")/../../install.sh}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
source <(sed -n '/^check_database() {$/,/^}$/p; /^rollback_database() {$/,/^}$/p; /^upgrade() {$/,/^}$/p; /^saved()/p; /^die()/p' "$script" |
  sed 's|/var/backups/colab-nexus-v2|$backup_dir|g')
service=fixture.service mode=live port=12345 repo=example/test action=upgrade tag=v2.0.0
require_managed(){ :; }
base_tools(){ :; }
fetch_binary(){ :; }
ip_upgrade_ready(){ return 1; }

systemctl(){
  [[ $2 == "$service" ]] || die '意外的服务名'
  printf '%s\n' "$1" >> "$state/events"
  local old_running=0
  if [[ -f $state/running && $(cat "$state/running") != "$tag" ]]; then old_running=1; fi
  if ((old_running)) && [[ $1 == stop || $1 == restart ]] && [[ ! -e $state/old-drained ]]; then
    # 旧服务在快照之后、退出之前仍提交写入（排水期间的最后一笔流水），或在窗口内新起训练任务。
    touch "$state/old-drained"
    python3 -I - "$data/nexus_v2.db" "$scenario" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    if sys.argv[2] == "late-blocker":
        db.execute("INSERT INTO training_jobs VALUES('training')")
    else:
        db.execute("INSERT INTO ledger VALUES('old-service-last-write')")
PY
  fi
  if [[ $1 == stop ]]; then
    if [[ $scenario == stop-failed ]] && ! ((old_running)); then return 1; fi
    if [[ $scenario == old-stop-failed ]] && ((old_running)); then return 1; fi
    rm -f "$state/running"
    return
  fi
  [[ $1 == restart || $1 == start ]] || die '意外的服务操作'
  cp "$app/colab-nexus" "$state/running"
  [[ $(cat "$state/running") == "$tag" ]] || return 0
  if [[ $scenario == corrupt-live ]]; then
    printf 'not a valid sqlite database!!!' > "$data/nexus_v2.db"
    rm -f "$data/nexus_v2.db-wal" "$data/nexus_v2.db-shm"
    return 0
  elif [[ $scenario == corrupt-wal ]]; then
    python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
db = sqlite3.connect(sys.argv[1])
db.execute("PRAGMA journal_mode=WAL")
db.execute("DROP TABLE goose_db_version")
db.commit()
import os
os._exit(0)
PY
    return 0
  fi
  python3 -I - "$data/nexus_v2.db" "$scenario" <<'PY'
import os, sqlite3, sys
db = sqlite3.connect(sys.argv[1])
db.execute("PRAGMA journal_mode=WAL")
db.execute("UPDATE records SET value='new'")
if sys.argv[2] != "same":
    db.execute("INSERT INTO goose_db_version VALUES(?, 1)", (33 if sys.argv[2] == "gap" else 35,))
    db.execute("CREATE TABLE upgraded(id INTEGER)")
db.commit()
if sys.argv[2] == "clean":
    db.close()
# 其他场景模拟异常退出，迁移仅在 WAL 中。
os._exit(0)
PY
  if [[ $scenario == bad-backup ]]; then
    printf broken > "$dest/nexus_v2.db"
  elif [[ $scenario == unsafe-sidecar ]]; then
    ln -s "$state/running" "$data/nexus_v2.db-journal"
  fi
}

wait_health(){
  [[ $(cat "$state/running") == "$1" ]] || return 1
  if [[ $1 == "$tag" ]]; then
    # 新版健康检查运行时，独立进程不得拿到恢复许可。
    if ! flock -sn "$app/colab-nexus" true; then touch "$state/guarded"; fi
    [[ $scenario == ip ]]; return
  fi
  # 旧程序只能处理迁移前的库。
  python3 -I - "$data/nexus_v2.db" <<'PY' || return 1
import sqlite3, sys
with sqlite3.connect("file:" + sys.argv[1] + "?mode=ro", uri=True) as db:
    assert db.execute("SELECT max(version_id) FROM goose_db_version").fetchone() == (34,)
    assert db.execute("PRAGMA integrity_check").fetchall() == [("ok",)]
PY
  touch "$state/healthy"
}

test_upgrade_database_rollback(){
  local scenario=$1 state=$work/$1
  local app=$state/app data=$state/data conf=$state/conf tmp=$state/tmp backup_dir=$state/backups
  mkdir -p "$app" "$data" "$conf" "$tmp"
  for key in repo port mode; do printf '%s\n' "${!key}" > "$conf/$key"; done
  printf 'v1.0.0\n' > "$conf/tag"; cp "$conf/tag" "$app/colab-nexus"
  cp "$app/colab-nexus" "$state/running"
  printf '%s\n' "$tag" > "$tmp/binary"
  printf 'enable_ip() { :; }\n' > "$tmp/install.sh"
  if [[ $scenario == ip ]]; then touch "$conf/ip-https"; fi
  python3 -I - "$data/nexus_v2.db" <<'PY'
import os, sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.executescript("""
        CREATE TABLE racer_tasks(
            status TEXT, owner_id TEXT DEFAULT '', owner_heartbeat_at TEXT,
            finished_at TEXT, suspend_requested INTEGER DEFAULT 0,
            zero_cu_t4 INTEGER DEFAULT 0, max_attempts INTEGER DEFAULT 0
        );
        INSERT INTO racer_tasks(status, owner_id, finished_at, suspend_requested, zero_cu_t4, max_attempts)
            VALUES('queued', '', NULL, 0, 0, 0);
        CREATE TABLE training_jobs(status TEXT);
        CREATE TABLE goose_db_version(version_id INTEGER, is_applied INTEGER);
        INSERT INTO goose_db_version VALUES(34, 1);
        CREATE TABLE records(value TEXT);
        INSERT INTO records VALUES('old');
        CREATE TABLE ledger(note TEXT);
    """)
os.chmod(sys.argv[1], 0o640)
PY
  local rc=0
  set +e
  (set -e; upgrade) > "$state/result" 2>&1
  rc=$?
  set -e
  [[ $rc == 1 && $(saved tag) == v1.0.0 ]]
  if [[ $scenario == old-stop-failed || $scenario == late-blocker ]]; then
    # 停旧服务或最终快照失败：不得切换程序，须重新启动原程序并解除挂起租约。
    [[ $(cat "$state/events") == $'stop\nstart' && -f $state/healthy && ! -e $state/guarded ]] ||
      { printf '%s 事件序列：%s\n' "$scenario" "$(tr '\n' ' ' < "$state/events")"; return 1; }
    cmp "$app/colab-nexus" "$conf/tag"
    [[ ! -e $app/colab-nexus.new ]]
    python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect("file:" + sys.argv[1] + "?mode=ro", uri=True) as db:
    lease_val, = db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()
    assert lease_val == -1, f"中止升级后未解除挂起租约：{lease_val}"
PY
    printf '通过 test_upgrade_database_rollback %s\n' "$scenario"
    return
  fi
  [[ -f $state/guarded ]] || { echo '新版未通过健康和入口验证前已有恢复许可'; return 1; }
  if [[ $scenario == stop-failed || $scenario == bad-backup || $scenario == unsafe-sidecar ]]; then
    [[ $(cat "$state/events") == $'stop\nrestart\nstop' && ! -e $state/healthy ]]
    grep -q '未启动旧程序' "$state/result"
  else
    python3 -I - "$data/nexus_v2.db" "$scenario" "$backup_dir"/upgrade-* <<'PY'
from pathlib import Path
import os, sqlite3, stat, sys
live, scenario, dest = sys.argv[1:]
failed = Path(dest) / "failed-database"
assert stat.S_IMODE(os.stat(live).st_mode) == 0o640, f"恢复后权限模式丢失：{oct(os.stat(live).st_mode)}"
with sqlite3.connect("file:" + live + "?mode=ro", uri=True) as db:
    version, = db.execute("SELECT max(version_id) FROM goose_db_version").fetchone()
    print(f"{scenario} 回滚后迁移号 {version}，预期 34", flush=True)
    assert version == 34
    assert db.execute("SELECT value FROM records").fetchone() == ("new" if scenario == "same" else "old",)
    assert not db.execute("SELECT name FROM sqlite_master WHERE name='upgraded'").fetchall()
    lease_val, = db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()
    assert lease_val == -1, f"{scenario} 回滚重启旧程序后未解除挂起租约：{lease_val}"
    # 旧服务在前置快照之后提交的写入必须保留在回滚后的业务库，不能只留在 failed-database。
    kept, = db.execute("SELECT count(*) FROM ledger WHERE note='old-service-last-write'").fetchone()
    print(f"{scenario} 旧服务最后写入 after rollback={kept}，预期 1", flush=True)
    assert kept == 1
if scenario == "same":
    assert not failed.exists()
elif scenario == "corrupt-live":
    assert (failed / "nexus_v2.db").read_bytes() == b"not a valid sqlite database!!!"
elif scenario == "corrupt-wal":
    assert (failed / "nexus_v2.db").stat().st_size > 0
else:
    for suffix in (("",) if scenario == "clean" else ("", "-wal", "-shm")):
        assert (failed / ("nexus_v2.db" + suffix)).stat().st_size > 0
    with sqlite3.connect("file:" + str(failed / "nexus_v2.db") + "?mode=ro", uri=True) as db:
        assert db.execute("SELECT version_id FROM goose_db_version ORDER BY version_id").fetchall() == ([(33,), (34,)] if scenario == "gap" else [(34,), (35,)])
PY
    [[ $(cat "$state/events") == $'stop\nrestart\nstop\nstart' && -f $state/healthy ]] ||
      { printf '%s 事件序列：%s\n' "$scenario" "$(tr '\n' ' ' < "$state/events")"; return 1; }
    cmp "$app/colab-nexus" "$conf/tag"
    if [[ $scenario == same ]]; then grep -q '保留当前数据库' "$state/result"
    else grep -q '数据库已恢复' "$state/result"; fi
  fi
  printf '通过 test_upgrade_database_rollback %s\n' "$scenario"
}
for scenario in health ip clean gap same corrupt-live corrupt-wal stop-failed bad-backup unsafe-sidecar old-stop-failed late-blocker; do
  test_upgrade_database_rollback "$scenario"
done

# 验证跨大版本升级自动刷新匹配历史官方模板的主服务单元，且绝不覆写手工改动过的单元。
(
  state=$work/unit-refresh
  app=$state/app data=$state/data conf=$state/conf tmp=$state/tmp backup_dir=$state/backups
  unit=$state/colab-nexus-v2.service user=colab-nexus-svc
  mkdir -p "$app" "$data" "$conf" "$tmp"
  for key in repo port mode; do printf '%s\n' "${!key}" > "$conf/$key"; done
  printf 'v2.2.26\n' > "$conf/tag"; cp "$conf/tag" "$app/colab-nexus"
  printf '%s\n' "$tag" > "$tmp/binary"
  printf '#!/usr/bin/env bash\n' > "$tmp/install.sh"
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.executescript("CREATE TABLE racer_tasks(status TEXT); CREATE TABLE training_jobs(status TEXT);")
PY
  cat > "$unit" <<UNIT
[Unit]
Description=星穹算力台
After=network-online.target
Wants=network-online.target
[Service]
User=$user
Group=$user
WorkingDirectory=$app
Environment=HOME=$data
Environment=COLAB_NEXUS_HOST=127.0.0.1
Environment=COLAB_NEXUS_PORT=$port
Environment=COLAB_NEXUS_MODE=$mode
Environment=COLAB_NEXUS_DATA_DIR=$data
Environment=COLAB_NEXUS_CLI_BIN=$app/cli/bin/colab
Environment=COLAB_NEXUS_TRUST_PROXY_HEADERS=true
Environment=COLAB_NEXUS_TRUSTED_PROXIES=127.0.0.1,::1
ExecStart=$app/colab-nexus serve
Restart=on-failure
RestartSec=3
UMask=0077
NoNewPrivileges=true
PrivateTmp=true
[Install]
WantedBy=multi-user.target
UNIT
  say(){ printf '%s\n' "$*"; }
  save(){ printf '%s\n' "$2" > "$conf/$1"; }
  health(){ return 1; }
  wait_health(){ return 0; }
  systemctl(){ printf '%s\n' "$*" >> "$state/unit-events"; return 0; }
  upgrade >"$state/out" 2>&1
  grep -Fq 'LimitNOFILE=65536' "$unit"
  grep -Fq 'ProtectSystem=full' "$unit"
  grep -Fq 'daemon-reload' "$state/unit-events"
  # 手工改写单元后再次升级：不得覆盖手工配置，也不触发多余 daemon-reload。
  printf '# custom admin override\n' >> "$unit"
  cp "$unit" "$state/unit.custom"
  printf 'v2.2.45\n' > "$conf/tag"; cp "$conf/tag" "$app/colab-nexus"
  tag=v2.2.46; printf '%s\n' "$tag" > "$tmp/binary"
  : > "$state/unit-events"
  upgrade >"$state/out2" 2>&1
  cmp -s "$unit" "$state/unit.custom"
  ! grep -Fq 'daemon-reload' "$state/unit-events"
  echo '通过：跨大版本升级原子刷新官方旧单元并保留手工改写单元'
)

# S54 S53-P2-67：中止恢复原程序健康检查失败不得反向放行租约、回滚 .recovery 须持有排他验证锁、面板更新摘要不得覆盖真实任务阻塞原因。
(
  # 1) 中止恢复分支：停旧服务失败且重启原程序健康检查失败时，必须保持正租约不提前释放。
  state=$work/s54-p2-67-abort-unhealthy
  app=$state/app data=$state/data conf=$state/conf tmp=$state/tmp backup_dir=$state/backups
  mkdir -p "$app" "$data" "$conf" "$tmp"
  for key in repo port mode; do printf '%s\n' "${!key}" > "$conf/$key"; done
  printf 'v1.0.0\n' > "$conf/tag"; cp "$conf/tag" "$app/colab-nexus"
  printf '%s\n' "$tag" > "$tmp/binary"
  printf 'enable_ip() { :; }\n' > "$tmp/install.sh"
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.executescript("""
        CREATE TABLE racer_tasks(
            status TEXT, owner_id TEXT DEFAULT '', owner_heartbeat_at TEXT,
            finished_at TEXT, suspend_requested INTEGER DEFAULT 0,
            zero_cu_t4 INTEGER DEFAULT 0, max_attempts INTEGER DEFAULT 0
        );
        INSERT INTO racer_tasks(status, owner_id, finished_at, suspend_requested, zero_cu_t4, max_attempts)
            VALUES('queued', '', NULL, 0, 0, 0);
        CREATE TABLE training_jobs(status TEXT);
    """)
PY
  systemctl() {
    case $1 in
      stop) return 1;;
      start) return 0;;
      *) return 0;;
    esac
  }
  wait_health() { return 1; }
  rc=0
  set +e
  (set -e; upgrade) >"$state/result" 2>&1
  rc=$?
  set -e
  [[ $rc == 1 ]]
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys, time
with sqlite3.connect("file:" + sys.argv[1] + "?mode=ro", uri=True) as db:
    lease_val, = db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()
    assert lease_val > int(time.time()), f"S54 S53-P2-67 失败：原程序健康检查异常时反向释放了抢卡租约，suspend_requested={lease_val}"
PY
  echo '通过 S54 S53-P2-67 (1/3)：中止恢复原程序健康检查失败时保留抢卡挂起租约'

  # 2) 回滚旧程序分支：.recovery 替换到 $app/colab-nexus 后的新 inode 在旧程序 wait_health 期间必须持有排他锁。
  state=$work/s54-p2-67-recovery-lock
  app=$state/app data=$state/data conf=$state/conf tmp=$state/tmp backup_dir=$state/backups
  mkdir -p "$app" "$data" "$conf" "$tmp"
  for key in repo port mode; do printf '%s\n' "${!key}" > "$conf/$key"; done
  printf 'v1.0.0\n' > "$conf/tag"; cp "$conf/tag" "$app/colab-nexus"
  cp "$app/colab-nexus" "$state/running"
  printf '%s\n' "$tag" > "$tmp/binary"
  printf 'enable_ip() { :; }\n' > "$tmp/install.sh"
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.executescript("""
        CREATE TABLE racer_tasks(
            status TEXT, owner_id TEXT DEFAULT '', owner_heartbeat_at TEXT,
            finished_at TEXT, suspend_requested INTEGER DEFAULT 0,
            zero_cu_t4 INTEGER DEFAULT 0, max_attempts INTEGER DEFAULT 0
        );
        INSERT INTO racer_tasks(status, owner_id, finished_at, suspend_requested, zero_cu_t4, max_attempts)
            VALUES('queued', '', NULL, 0, 0, 0);
        CREATE TABLE training_jobs(status TEXT);
        CREATE TABLE goose_db_version(version_id INTEGER, is_applied INTEGER);
        INSERT INTO goose_db_version VALUES(34, 1);
    """)
PY
  systemctl() {
    case $1 in
      stop) rm -f "$state/running"; return 0;;
      restart|start) cp "$app/colab-nexus" "$state/running"; return 0;;
      *) return 0;;
    esac
  }
  wait_health() {
    if [[ $1 == "$tag" ]]; then
      if ! flock -sn "$app/colab-nexus" true; then touch "$state/new-guarded"; fi
      return 1
    fi
    if ! flock -sn "$app/colab-nexus" true; then touch "$state/recovery-guarded"; fi
    return 0
  }
  rc=0
  set +e
  (set -e; upgrade) >"$state/result" 2>&1
  rc=$?
  set -e
  [[ $rc == 1 && -f $state/new-guarded ]]
  [[ -f $state/recovery-guarded ]] || { echo 'S54 S53-P2-67 失败：回滚 .recovery 新索引节点脱离 validation_fd 排他锁' >&2; exit 1; }
  flock -sn "$app/colab-nexus" true || { echo 'S54 S53-P2-67 失败：回滚完成后未释放旧程序验证锁' >&2; exit 1; }
  echo '通过 S54 S53-P2-67 (2/3)：回滚 .recovery 新索引节点在旧程序验证期持有排他锁并在完成后释放'

  # 3) process_panel_update 失败日志摘要：不得让尾行泛化安装器提示覆盖前文真实任务阻塞原因。
  state=$work/s54-p2-67-panel-detail
  mkdir -p "$state/state" "$state/run/inbox" "$state/tmp" "$state/conf"
  (
    source <(sed -n '/^say() /p; /^die() /p; /^saved() /p; /^require_managed() /p; /^managed() /p; /^update_result() {$/,/^}$/p; /^consume_update_request() {$/,/^}$/p; /^process_panel_update() {$/,/^}$/p' "$script" |
      sed "s|/run/lock/colab-nexus-v2.install.lock|$state/install.lock|g")
    conf=$state/conf tmp=$state/tmp update_state=$state/state update_run=$state/run
    official_repo=yys9253462-gif/colab-fleet marker='星穹算力台 VPS 安装器 1'
    printf '%s\n' "$marker" >"$conf/managed"
    printf '1\n' >"$conf/panel-updates"
    printf '%s\n' "$official_repo" >"$conf/repo"
    printf 'v1.0.0\n' >"$conf/tag"
    printf '8765\n' >"$conf/port"
    printf 'live\n' >"$conf/mode"
    read_update_request() { printf 'v1.0.1\n'; }
    latest_release_tag() { printf 'v1.0.1\n'; }
    check_database() { return 0; }
    sync_panel_updates() { :; }
    for case_name in racer-blocker deploy-blocker drain-timeout normal-tail; do
      touch "$update_run/inbox/request"
      upgrade() {
        case "$case_name" in
          racer-blocker)
            printf '存在进行中的抢卡或训练任务，本次操作已停止。\n' >&2
            die '停止旧服务后的最终数据库快照未通过检查，未切换程序，原程序已重新启动并通过健康检查。备份 /tmp/b'
            ;;
          deploy-blocker)
            printf '存在进行中的模型部署或停止任务，本次操作已停止。\n' >&2
            die '停止旧服务后的最终数据库快照未通过检查，未切换程序，原程序已重新启动并通过健康检查。备份 /tmp/b'
            ;;
          drain-timeout)
            printf '安装器：抢卡尚未完成收尾，未切换程序，已解除本次挂起请求。\n' >&2
            die '无法续期抢卡挂起租约，未切换程序，原程序已重新启动并通过健康检查。备份 /tmp/b'
            ;;
          normal-tail)
            die '官方最新正式版已变化，请重新检查更新。'
            ;;
        esac
      }
      process_panel_update >/dev/null 2>&1
      python3 -I - "$update_state/status.json" "$case_name" <<'PY'
import json, sys
rec = json.load(open(sys.argv[1], encoding="utf-8"))
case_name = sys.argv[2]
assert rec["status"] == "failed", rec
msg = rec["message"]
expected = {
    "racer-blocker": "存在进行中的抢卡或训练任务",
    "deploy-blocker": "存在进行中的模型部署或停止任务",
    "drain-timeout": "抢卡尚未完成收尾",
    "normal-tail": "官方最新正式版已变化",
}[case_name]
assert expected in msg, f"S54 S53-P2-67 失败({case_name})：真实根因被覆盖，实际 message={msg!r}"
PY
    done
  )
  echo '通过 S54 S53-P2-67 (3/3)：process_panel_update 保留真实任务阻塞原因不被尾行覆盖'
)
