#!/usr/bin/env bash
# 运行安装器的升级和数据库逻辑。只替换下载、服务管理及健康探针，所有数据均在临时目录。
set -euo pipefail
umask 077
script=$(realpath "${1:-$(dirname "$0")/../../install.sh}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
source <(sed -n '/^check_database() {$/,/^}$/p; /^rollback_database() {$/,/^}$/p; /^rollback_switched_upgrade() {$/,/^}$/p; /^upgrade() {$/,/^}$/p; /^saved()/p; /^die()/p' "$script" |
  sed 's|/var/backups/colab-nexus-v2|$backup_dir|g')
service=fixture.service mode=live port=12345 repo=example/test action=upgrade tag=v2.0.0
require_managed(){ :; }
guard_managed_database(){ :; } # 独立测试覆盖实际配置门禁；本用例只运行隔离升级流程。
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
    grep -q '未启动旧程序' "$state/result" || { printf '%s 实际输出：\n' "$scenario" >&2; cat "$state/result" >&2; return 1; }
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
      sed "s|/run/colab-nexus-v2/install.lock|$state/install.lock|g")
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

# S62-1（P1-02）：rollback_database 必须先删除伴生文件并 fsync 目录再原子替换主库、支持真实 -journal 热日志与 failed-database 重入。
(
  state=$work/s62-rollback-order
  data=$state/data backup=$state/backup
  mkdir -p "$data" "$backup"
  python3 -I - "$data/nexus_v2.db" "$backup/nexus_v2.db" <<'PY'
import sqlite3, sys
for p, ver, val in ((sys.argv[1], 35, "new"), (sys.argv[2], 34, "old")):
    with sqlite3.connect(p) as db:
        db.execute("CREATE TABLE goose_db_version(version_id INTEGER, is_applied INTEGER)")
        db.execute("INSERT INTO goose_db_version VALUES(?, 1)", (ver,))
        db.execute("CREATE TABLE records(value TEXT)")
        db.execute("INSERT INTO records VALUES(?)", (val,))
        db.commit()
PY
  # 写入常规 -journal 热日志与预置已存在的 failed-database 模拟半截回滚重入。
  printf 'fake-hot-journal-bytes' >"$data/nexus_v2.db-journal"
  mkdir -p "$backup/failed-database"
  printf 'prior-attempt\n' >"$backup/failed-database/marker"

  # 1) 源码序断言：rollback_database 中 side.unlink 必须严格早于 os.replace(staged, live)，且 failed 目录执行 fsync。
  python3 -I - "$script" <<'PY'
import pathlib, sys
body = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8").split("\nrollback_database() {\n", 1)[1].split("\n}\n", 1)[0]
idx_unlink = body.index("side.unlink(")
idx_replace = body.index("os.replace(staged, live)")
assert idx_unlink < idx_replace, f"S62-1 失败：os.replace({idx_replace}) 仍早于 side.unlink({idx_unlink})"
PY

  # 2) 动态实跑：存在常规 -journal 与已存在 failed-database 时仍成功回滚并清除 -journal。
  out=$(rollback_database "$backup" 2>&1) || { echo "S62-1 失败：failed-database 重入回滚报错：$out" >&2; exit 1; }
  [[ ! -e $data/nexus_v2.db-journal ]] || { echo 'S62-1 失败：常规 -journal 未清理' >&2; exit 1; }
  [[ -f $backup/failed-database/marker ]] || { echo 'S62-1 失败：覆写了既有的 failed-database 目录' >&2; exit 1; }
  reentry_dirs=("$backup"/failed-database-*)
  [[ -d ${reentry_dirs[0]} && -f ${reentry_dirs[0]}/nexus_v2.db-journal ]] ||
    { echo 'S62-1 失败：重入回滚未将新失败现场与 -journal 落盘至独立目录' >&2; exit 1; }
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect("file:" + sys.argv[1] + "?mode=ro", uri=True) as db:
    assert db.execute("SELECT max(version_id) FROM goose_db_version").fetchone() == (34,)
    assert db.execute("SELECT value FROM records").fetchone() == ("old",)
PY
  echo '通过 S62-1：rollback_database 先清理 -wal/-shm/-journal 伴生文件并 fsync 再原子替换主库，支持 failed-database 重入'
)

# S62-2（P1-01）：upgrade() 挂起排水或停服阶段遇 SIGTERM，cleanup() 必须释放租约并拉回已停服务；健康通过后落盘 tag 失败仍放行抢卡。
(
  # 场景甲：在已拿到租约后的备份阶段收到 SIGTERM -> cleanup() 清理 .new 并解除挂起租约。
  state=$work/s62-sigterm-leased
  app=$state/app data=$state/data conf=$state/conf tmp=$state/tmp backup_dir=$state/backups
  mkdir -p "$app" "$data" "$conf" "$tmp"
  for key in repo port mode; do printf '%s\n' "${!key}" >"$conf/$key"; done
  printf 'v1.0.0\n' >"$conf/tag"; cp "$conf/tag" "$app/colab-nexus"
  printf '%s\n' "$tag" >"$tmp/binary"
  printf '#!/usr/bin/env bash\n' >"$tmp/install.sh"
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
  set +e
  (
    set -euo pipefail
    ip_rollback=0 ip_nginx_challenge='' rollback_nginx=0 rollback_proxy=0 preserve_tmp=0
    upgrade_phase=none upgrade_dest='' upgrade_unit_refreshed=0 upgrade_validation_fd='' pause_lease=''
    source <(sed -n '/^say() /p; /^cleanup() {$/,/^}$/p' "$script")
    trap cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    cp() {
      if [[ $* == *"$app/colab-nexus"* ]]; then
        touch "$app/colab-nexus.new"
        kill -TERM "$BASHPID"
      fi
      command cp "$@"
    }
    upgrade
  ) >"$state/out" 2>&1
  rc=$?
  set -e
  [[ $rc == 143 ]] || { echo "S62-2 甲失败：预期 SIGTERM 退出码 143，实际 $rc" >&2; cat "$state/out" >&2; exit 1; }
  [[ ! -e $app/colab-nexus.new ]] || { echo 'S62-2 甲失败：中断后残留 colab-nexus.new' >&2; exit 1; }
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect("file:" + sys.argv[1] + "?mode=ro", uri=True) as db:
    val, = db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()
    assert val == -1, f"S62-2 甲失败：leased 阶段 SIGTERM 后未释放挂起租约，suspend_requested={val}"
PY

  # 场景乙：systemctl stop 已停服后收到 SIGTERM -> cleanup() 拉回原服务通过健康检查并解除租约。
  state=$work/s62-sigterm-stopped
  app=$state/app data=$state/data conf=$state/conf tmp=$state/tmp backup_dir=$state/backups
  mkdir -p "$app" "$data" "$conf" "$tmp"
  for key in repo port mode; do printf '%s\n' "${!key}" >"$conf/$key"; done
  printf 'v1.0.0\n' >"$conf/tag"; cp "$conf/tag" "$app/colab-nexus"
  cp "$app/colab-nexus" "$state/running"
  printf '%s\n' "$tag" >"$tmp/binary"
  printf '#!/usr/bin/env bash\n' >"$tmp/install.sh"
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
  set +e
  (
    set -euo pipefail
    ip_rollback=0 ip_nginx_challenge='' rollback_nginx=0 rollback_proxy=0 preserve_tmp=0
    upgrade_phase=none upgrade_dest='' upgrade_unit_refreshed=0 upgrade_validation_fd='' pause_lease=''
    source <(sed -n '/^say() /p; /^cleanup() {$/,/^}$/p' "$script")
    trap cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    systemctl() {
      printf '%s\n' "$1" >>"$state/events"
      case "$1" in
        stop) rm -f "$state/running"; return 0 ;;
        start) cp "$app/colab-nexus" "$state/running"; return 0 ;;
        *) return 0 ;;
      esac
    }
    wait_health() { [[ -f $state/running && $(cat "$state/running") == "$1" ]]; }
    mv() {
      if [[ $* == *"$app/colab-nexus.new"* ]]; then
        kill -TERM "$BASHPID"
      fi
      command mv "$@"
    }
    upgrade
  ) >"$state/out" 2>&1
  rc=$?
  set -e
  [[ $rc == 143 ]] || { echo "S62-2 乙失败：预期 SIGTERM 退出码 143，实际 $rc" >&2; cat "$state/out" >&2; exit 1; }
  [[ -f $state/running && $(cat "$state/running") == v1.0.0 ]] ||
    { echo 'S62-2 乙失败：停服中断后 cleanup() 未拉回原服务' >&2; cat "$state/out" >&2; exit 1; }
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect("file:" + sys.argv[1] + "?mode=ro", uri=True) as db:
    val, = db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()
    assert val == -1, f"S62-2 乙失败：停服中断拉回旧服后未释放租约，suspend_requested={val}"
PY

  # 场景丙：新版已通过 wait_health，随后 save tag 失败 -> 仍须释放验证锁并执行 approved 放行抢卡。
  state=$work/s62-posthealth-savefail
  app=$state/app data=$state/data conf=$state/conf tmp=$state/tmp backup_dir=$state/backups
  mkdir -p "$app" "$data" "$conf" "$tmp"
  for key in repo port mode; do printf '%s\n' "${!key}" >"$conf/$key"; done
  printf 'v1.0.0\n' >"$conf/tag"; cp "$conf/tag" "$app/colab-nexus"
  printf '%s\n' "$tag" >"$tmp/binary"
  printf '#!/usr/bin/env bash\n' >"$tmp/install.sh"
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
  set +e
  (
    set -euo pipefail
    say() { printf '%s\n' "$*"; }
    save() { return 1; }
    systemctl() { return 0; }
    wait_health() { return 0; }
    upgrade
  ) >"$state/out" 2>&1
  rc=$?
  set -e
  [[ $rc != 0 ]] || { echo 'S62-2 丙失败：save tag 失败时应报错退出' >&2; exit 1; }
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect("file:" + sys.argv[1] + "?mode=ro", uri=True) as db:
    val, = db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()
    assert val == -1, f"S62-2 丙失败：健康通过后 save tag 失败未放行抢卡，suspend_requested={val}"
PY
  echo '通过 S62-2：挂起排水与停服中断 cleanup() 释放租约并拉回旧服，健康后落盘失败仍放行抢卡'
)

# S65 回归套件：覆盖 S64-A33-04/S64-A34-01（面板更新子壳信号自愈）、S64-A34-02（switched 阶段双锁不变量）、
# S64-A34-03（save 写盘失败零覆写）、SE-OPS-01/S64-A34-06（备份空间预检/半残清理/份数裁剪）、SE-OPS-02（内存封顶刷新）与 S64-A33-05（0700 独占锁）。
(
  # S65-1：真实 save() 在 if ! save 语境下写入失败，绝不以 0 字节覆写原文件，且返回非零并清理 .new。
  state=$work/s65-save-atomic
  mkdir -p "$state/conf"
  (
    set -euo pipefail
    conf="$state/conf"
    printf 'v1.0.0\n' >"$conf/tag"
    source <(sed -n '/^save() /p' "$script")
    printf() { return 1; }
    finalize_failed=0
    if ! save tag 'v2.0.0'; then finalize_failed=1; fi
    unset -f printf
    [[ $finalize_failed == 1 ]] || { echo 'S65-1 失败：save 写盘失败仍返回 0' >&2; exit 1; }
    [[ $(cat "$conf/tag") == 'v1.0.0' ]] || { echo 'S65-1 失败：原 tag 文件被破坏或清空' >&2; exit 1; }
    [[ ! -e $conf/tag.new ]] || { echo 'S65-1 失败：残留了 tag.new' >&2; exit 1; }
  )
  echo '通过 S65-1：save() 在 if ! save 下遇写盘失败不覆写原配置并返回非零'

  # S65-2：cleanup() 在 switched 阶段遇中断时，停服瞬间新版仍持有 flock 排他锁，回滚旧程序 wait_health 期间新索引节点持有 flock 排他锁。
  state=$work/s65-switched-lock
  mkdir -p "$state/tmp" "$state/app" "$state/conf" "$state/data" "$state/bak"
  (
    set -euo pipefail
    tmp="$state/tmp" app="$state/app" conf="$state/conf" data="$state/data" upgrade_dest="$state/bak"
    printf 'v1.0.0\n' >"$conf/tag"
    printf 'old-bin\n' >"$upgrade_dest/colab-nexus"
    printf 'new-bin\n' >"$app/colab-nexus"
    exec {vfd}<"$app/colab-nexus"
    flock -xn "$vfd"
    upgrade_validation_fd=$vfd upgrade_phase=switched upgrade_unit_refreshed=0
    pause_lease=9999999999 service=colab-nexus-v2.service
    ip_rollback=0 ip_nginx_challenge='' rollback_nginx=0 rollback_proxy=0 preserve_tmp=0
    source <(sed -n '/^say() /p; /^saved() /p; /^rollback_switched_upgrade() {$/,/^}$/p; /^cleanup() {$/,/^}$/p' "$script")
    check_database() { return 0; }
    rollback_database() { return 0; }
    systemctl() {
      if [[ $1 == stop ]]; then
        if flock -sn "$app/colab-nexus" true; then
          echo 'BROKEN_STOP_UNLOCKED' >>"$state/trace"
        else
          echo 'OK_STOP_LOCKED' >>"$state/trace"
        fi
      fi
      return 0
    }
    wait_health() {
      if flock -sn "$app/colab-nexus" true; then
        echo 'BROKEN_RECOVERY_UNLOCKED' >>"$state/trace"
      else
        echo 'OK_RECOVERY_LOCKED' >>"$state/trace"
      fi
      return 0
    }
    trap cleanup EXIT
    exit 143
  ) >/dev/null 2>&1 || true
  grep -Fxq 'OK_STOP_LOCKED' "$state/trace" || { echo "S65-2 失败：switched 停服前过早释放新版验证锁：$(cat "$state/trace")" >&2; exit 1; }
  grep -Fxq 'OK_RECOVERY_LOCKED' "$state/trace" || { echo "S65-2 失败：switched 回滚旧服 wait_health 期间缺少验证锁：$(cat "$state/trace")" >&2; exit 1; }
  flock -sn "$state/app/colab-nexus" true || { echo 'S65-2 失败：switched 回滚完成后未释放旧服验证锁' >&2; exit 1; }
  echo '通过 S65-2：cleanup() switched 阶段严格守住停服持锁与旧程序新索引节点重锁不变量'

  # S65-3：process_panel_update 子壳中 upgrade 处于 stopped 阶段收到 SIGTERM 时，子壳执行 cleanup 拉回旧服务并保留 $tmp/progress。
  state=$work/s65-panel-subshell-sigterm
  mkdir -p "$state/state" "$state/run/inbox" "$state/tmp" "$state/conf" "$state/app" "$state/data"
  (
    set -euo pipefail
    source <(sed -n '/^say() /p; /^die() /p; /^saved() /p; /^require_managed() /p; /^managed() /p; /^cleanup() {$/,/^}$/p; /^update_result() {$/,/^}$/p; /^consume_update_request() {$/,/^}$/p; /^process_panel_update() {$/,/^}$/p' "$script")
    install_lock_file="$state/lockdir/install.lock"
    app=$state/app data=$state/data conf=$state/conf tmp=$state/tmp update_state=$state/state update_run=$state/run
    service=colab-nexus-v2.service official_repo=yys9253462-gif/colab-fleet marker='星穹算力台 VPS 安装器 1'
    printf '%s\n' "$marker" >"$conf/managed"
    printf '1\n' >"$conf/panel-updates"
    printf '%s\n' "$official_repo" >"$conf/repo"
    printf 'v1.0.0\n' >"$conf/tag"
    printf '8765\n' >"$conf/port"
    printf 'live\n' >"$conf/mode"
    touch "$update_run/inbox/request"
    read_update_request() { printf 'v1.0.1\n'; }
    latest_release_tag() { printf 'v1.0.1\n'; }
    check_database() {
      if [[ ${pause_races:-} == release ]]; then touch "$state/lease-released"; fi
      return 0
    }
    systemctl() {
      if [[ $1 == start ]]; then touch "$state/restarted-old"; fi
      return 0
    }
    wait_health() { [[ -f $state/restarted-old ]]; }
    sync_panel_updates() { :; }
    upgrade() {
      pause_lease=9999999999
      upgrade_phase=stopped
      kill -TERM "$BASHPID"
    }
    process_panel_update >/dev/null 2>&1
    [[ -d $state/lockdir && $(stat -c %a "$state/lockdir") == 700 ]] ||
      { echo 'S65-3 失败：锁目录权限非 0700' >&2; exit 1; }
    [[ -f $state/restarted-old && -f $state/lease-released ]] ||
      { echo 'S65-3 失败：面板子壳收到 SIGTERM 未触发 cleanup 拉回服务或释放租约' >&2; exit 1; }
    [[ -f $state/tmp/progress ]] ||
      { echo 'S65-3 失败：子壳 cleanup 误删了父壳 $tmp/progress' >&2; exit 1; }
  )
  echo '通过 S65-3：process_panel_update 子壳注册独立中断陷阱（保留 $tmp 且拉回旧服释租约），并使用 0700 独占锁目录'

  # S65-4：SE-OPS-01 & S64-A34-06 备份磁盘空间预检 + 切换前失败自动清理半残备份 + 升级成功自动按份数裁剪 + SE-OPS-02 内存封顶单元刷新。
  state=$work/s65-backup-and-unit
  app=$state/app data=$state/data conf=$state/conf tmp=$state/tmp backup_dir=$state/backups
  unit=$state/colab-nexus-v2.service user=colab-nexus-svc
  mkdir -p "$app" "$data" "$conf" "$tmp" "$backup_dir"
  for key in repo port mode; do printf '%s\n' "${!key}" >"$conf/$key"; done
  printf 'v1.0.0\n' >"$conf/tag"; printf 'v1.0.0\n' >"$app/colab-nexus"
  printf 'v2.0.0\n' >"$tmp/binary"; printf '#!/usr/bin/env bash\n' >"$tmp/install.sh"
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.executescript("""
        CREATE TABLE racer_tasks(
            status TEXT, owner_id TEXT DEFAULT '', owner_heartbeat_at TEXT,
            finished_at TEXT, suspend_requested INTEGER DEFAULT 0,
            zero_cu_t4 INTEGER DEFAULT 0, max_attempts INTEGER DEFAULT 0
        );
        CREATE TABLE training_jobs(status TEXT);
    """)
PY
  # 4a) 模拟剩余空间不足：应直接拦截且不建新备份目录。
  set +e
  (
    set -euo pipefail
    say() { printf '%s\n' "$*"; }
    COLAB_FLEET_MIN_UPGRADE_FREE_MB=999999999 upgrade
  ) >"$state/out-nospace" 2>&1
  rc_ns=$?
  set -e
  [[ $rc_ns != 0 ]] && grep -Fq '剩余空间不足' "$state/out-nospace" ||
    { echo "S65-4a 失败：剩余空间不足未拦截：$(cat "$state/out-nospace")" >&2; exit 1; }
  [[ $(find "$backup_dir" -mindepth 1 -maxdepth 1 -name 'upgrade-*' | wc -l) == 0 ]] ||
    { echo 'S65-4a 失败：空间不足拦截前泄漏了升级备份目录' >&2; exit 1; }

  # 4b) 切换前校验失败（install -m 0755 .new 失败）：必须自动清理本次半残备份目录。
  set +e
  (
    set -euo pipefail
    say() { printf '%s\n' "$*"; }
    install() {
      if [[ $* == *"$app/colab-nexus.new"* ]]; then return 1; fi
      command install "$@"
    }
    upgrade
  ) >"$state/out-prefail" 2>&1
  rc_pf=$?
  set -e
  [[ $rc_pf != 0 ]] || { echo 'S65-4b 失败：写 .new 失败应返回非零' >&2; exit 1; }
  [[ $(find "$backup_dir" -mindepth 1 -maxdepth 1 -name 'upgrade-*' | wc -l) == 0 ]] ||
    { echo 'S65-4b 失败：切换前失败未清理本次创建的半残备份目录' >&2; exit 1; }

  # 4c) 预置 4 份历史备份 + v2.2.x 已加固但无内存封顶的官方单元（且含旧 CLI 路径）-> 升级成功应刷新 MemoryHigh/MemoryMax 且裁剪至保留最新 2 份。
  for ts in 20261201T000000Z 20261202T000000Z 20261203T000000Z 20261204T000000Z; do
    mkdir -p "$backup_dir/upgrade-${ts}-AAA111"
  done
  cat >"$unit" <<UNIT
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
Environment=COLAB_NEXUS_CLI_BIN=/opt/colab-nexus/.venv/bin/colab
Environment=COLAB_NEXUS_TRUST_PROXY_HEADERS=true
Environment=COLAB_NEXUS_TRUSTED_PROXIES=127.0.0.1,::1
ExecStart=$app/colab-nexus serve
Restart=on-failure
RestartSec=3
TimeoutStopSec=15
LimitNOFILE=65536
ProtectSystem=full
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
UMask=0077
NoNewPrivileges=true
PrivateTmp=true
[Install]
WantedBy=multi-user.target
UNIT
  (
    set -euo pipefail
    say() { printf '%s\n' "$*"; }
    save() { printf '%s\n' "$2" >"$conf/$1"; }
    systemctl() { return 0; }
    wait_health() { return 0; }
    COLAB_FLEET_BACKUP_KEEP=2 upgrade
  ) >"$state/out-prune" 2>&1
  grep -Fxq 'MemoryHigh=1536M' "$unit" && grep -Fxq 'MemoryMax=2048M' "$unit" ||
    { echo "S65-4c 失败：历史官方单元未自动刷新内存封顶：$(cat "$unit")" >&2; exit 1; }
  if [[ ! -x /opt/colab-nexus/.venv/bin/colab ]]; then
    grep -Fxq "Environment=COLAB_NEXUS_CLI_BIN=$app/cli/bin/colab" "$unit" ||
      { echo "S65-4c 失败：新旧 CLI 均不存在时未按默认写入 \$app/cli/bin/colab：$(cat "$unit")" >&2; exit 1; }
  fi
  remain=$(find "$backup_dir" -mindepth 1 -maxdepth 1 -type d -name 'upgrade-*' | wc -l)
  [[ $remain == 2 ]] ||
    { echo "S65-4c 失败：备份裁剪未按 COLAB_FLEET_BACKUP_KEEP=2 保留 2 份，实际剩 $remain 份" >&2; exit 1; }
  echo '通过 S65-4：升级备份空间预检、切换前失败防泄漏、份数轮转裁剪与历史官方单元内存封顶自动刷新'

  # S65-4d：验证 SE-OPS-02 刷新单元时保留可用的历史 COLAB_NEXUS_CLI_BIN、二次升级幂等，以及新 CLI 就位后切换回 $app/cli/bin/colab。
  cli_state=$work/s65-unit-cli-preserve
  cli_app=$cli_state/app cli_data=$cli_state/data cli_conf=$cli_state/conf cli_tmp=$cli_state/tmp cli_bak=$cli_state/backups
  cli_unit=$cli_state/colab-nexus-v2.service
  legacy_cli=$cli_state/opt/colab-nexus/.venv/bin/colab
  mkdir -p "$cli_app" "$cli_data" "$cli_conf" "$cli_tmp" "$cli_bak" "$(dirname "$legacy_cli")"
  printf '#!/bin/sh\nexit 0\n' >"$legacy_cli"
  chmod 0755 "$legacy_cli"
  for key in repo port mode; do printf '%s\n' "${!key}" >"$cli_conf/$key"; done
  printf 'v1.0.0\n' >"$cli_conf/tag"; printf 'v1.0.0\n' >"$cli_app/colab-nexus"
  printf 'v2.0.0\n' >"$cli_tmp/binary"; printf '#!/usr/bin/env bash\n' >"$cli_tmp/install.sh"
  python3 -I - "$cli_data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.executescript("""
        CREATE TABLE racer_tasks(
            status TEXT, owner_id TEXT DEFAULT '', owner_heartbeat_at TEXT,
            finished_at TEXT, suspend_requested INTEGER DEFAULT 0,
            zero_cu_t4 INTEGER DEFAULT 0, max_attempts INTEGER DEFAULT 0
        );
        CREATE TABLE training_jobs(status TEXT);
    """)
PY
  # 4d-1：$app/cli/bin/colab 不存在，旧单元指向存在的旧可执行路径 -> 保留旧路径并补齐 MemoryHigh/MemoryMax。
  cat >"$cli_unit" <<UNIT
[Unit]
Description=星穹算力台
After=network-online.target
Wants=network-online.target
[Service]
User=$user
Group=$user
WorkingDirectory=$cli_app
Environment=HOME=$cli_data
Environment=COLAB_NEXUS_HOST=127.0.0.1
Environment=COLAB_NEXUS_PORT=$port
Environment=COLAB_NEXUS_MODE=$mode
Environment=COLAB_NEXUS_DATA_DIR=$cli_data
Environment=COLAB_NEXUS_CLI_BIN=$legacy_cli
Environment=COLAB_NEXUS_TRUST_PROXY_HEADERS=true
Environment=COLAB_NEXUS_TRUSTED_PROXIES=127.0.0.1,::1
ExecStart=$cli_app/colab-nexus serve
Restart=on-failure
RestartSec=3
TimeoutStopSec=15
LimitNOFILE=65536
ProtectSystem=full
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
UMask=0077
NoNewPrivileges=true
PrivateTmp=true
[Install]
WantedBy=multi-user.target
UNIT
  (
    set -euo pipefail
    app=$cli_app data=$cli_data conf=$cli_conf tmp=$cli_tmp backup_dir=$cli_bak unit=$cli_unit
    say() { printf '%s\n' "$*"; }
    save() { printf '%s\n' "$2" >"$conf/$1"; }
    systemctl() { printf '%s\n' "$1" >>"$cli_state/ctl-1"; return 0; }
    wait_health() { return 0; }
    upgrade
  ) >"$cli_state/out-1" 2>&1
  grep -Fxq "Environment=COLAB_NEXUS_CLI_BIN=$legacy_cli" "$cli_unit" ||
    { echo "S65-4d-1 失败：新 CLI 不存在时误覆写了可用旧 CLI 路径：$(cat "$cli_unit")" >&2; exit 1; }
  grep -Fxq 'MemoryHigh=1536M' "$cli_unit" && grep -Fxq 'MemoryMax=2048M' "$cli_unit" ||
    { echo "S65-4d-1 失败：保留旧 CLI 路径时未补齐内存封顶：$(cat "$cli_unit")" >&2; exit 1; }
  grep -Fxq 'daemon-reload' "$cli_state/ctl-1" ||
    { echo "S65-4d-1 失败：首次刷新单元未触发 daemon-reload" >&2; exit 1; }

  # 4d-2：相同状态下二次升级 -> cmp -s 命中，幂等不重复刷写单元、不重复触发 daemon-reload。
  printf 'v2.0.1\n' >"$cli_tmp/binary"
  (
    set -euo pipefail
    app=$cli_app data=$cli_data conf=$cli_conf tmp=$cli_tmp backup_dir=$cli_bak unit=$cli_unit
    tag=v2.0.1
    say() { printf '%s\n' "$*"; }
    save() { printf '%s\n' "$2" >"$conf/$1"; }
    systemctl() { printf '%s\n' "$1" >>"$cli_state/ctl-2"; return 0; }
    wait_health() { return 0; }
    upgrade
  ) >"$cli_state/out-2" 2>&1
  if grep -Fxq 'daemon-reload' "$cli_state/ctl-2"; then
    echo "S65-4d-2 失败：已保留旧 CLI 且补齐内存封顶的单元在二次升级时未命中幂等跳过，重复执行了 daemon-reload" >&2
    exit 1
  fi
  grep -Fxq "Environment=COLAB_NEXUS_CLI_BIN=$legacy_cli" "$cli_unit" ||
    { echo "S65-4d-2 失败：二次升级后旧 CLI 路径被篡改：$(cat "$cli_unit")" >&2; exit 1; }

  # 4d-3：当 $app/cli/bin/colab 存在且可执行，且旧单元指向官方历史路径 /opt/colab-nexus/.venv/bin/colab -> 升级后切换为 $app/cli/bin/colab。
  mkdir -p "$cli_app/cli/bin"
  printf '#!/bin/sh\nexit 0\n' >"$cli_app/cli/bin/colab"
  chmod 0755 "$cli_app/cli/bin/colab"
  sed -i "s|Environment=COLAB_NEXUS_CLI_BIN=$legacy_cli|Environment=COLAB_NEXUS_CLI_BIN=/opt/colab-nexus/.venv/bin/colab|" "$cli_unit"
  printf 'v2.0.2\n' >"$cli_tmp/binary"
  (
    set -euo pipefail
    app=$cli_app data=$cli_data conf=$cli_conf tmp=$cli_tmp backup_dir=$cli_bak unit=$cli_unit
    tag=v2.0.2
    say() { printf '%s\n' "$*"; }
    save() { printf '%s\n' "$2" >"$conf/$1"; }
    systemctl() { printf '%s\n' "$1" >>"$cli_state/ctl-3"; return 0; }
    wait_health() { return 0; }
    upgrade
  ) >"$cli_state/out-3" 2>&1
  grep -Fxq "Environment=COLAB_NEXUS_CLI_BIN=$cli_app/cli/bin/colab" "$cli_unit" ||
    { echo "S65-4d-3 失败：新 CLI 就位后未切换回 \$app/cli/bin/colab：$(cat "$cli_unit")" >&2; exit 1; }
  grep -Fxq 'MemoryHigh=1536M' "$cli_unit" && grep -Fxq 'MemoryMax=2048M' "$cli_unit" ||
    { echo "S65-4d-3 失败：切换新 CLI 后丢失内存封顶：$(cat "$cli_unit")" >&2; exit 1; }
  echo '通过 S65-4d：SE-OPS-02 保留可用历史 COLAB_NEXUS_CLI_BIN、二次升级幂等与新 CLI 就位后自动切换'

  # CL64-B10-P1-3：显式回滚正在执行 rollback_database 时收到 SIGTERM，upgrade_phase 已切为 rolling_back，cleanup() 绝不得重入二次回滚。
  state=$work/cl64-explicit-rollback-no-reentry
  mkdir -p "$state/tmp" "$state/app" "$state/conf" "$state/data" "$state/backups"
  (
    set -euo pipefail
    tmp="$state/tmp" app="$state/app" conf="$state/conf" data="$state/data" backup_dir="$state/backups"
    service=colab-nexus-v2.service mode=live port=12345 repo=example/test action=upgrade tag=v2.0.0
    for key in repo port mode; do printf '%s\n' "${!key}" >"$conf/$key"; done
    printf 'v1.0.0\n' >"$conf/tag"
    printf 'old-bin\n' >"$app/colab-nexus"
    printf 'new-bin\n' >"$tmp/binary"
    printf '#!/usr/bin/env bash\n' >"$tmp/install.sh"
    python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.executescript("""
        CREATE TABLE racer_tasks(
            status TEXT, owner_id TEXT DEFAULT '', owner_heartbeat_at TEXT,
            finished_at TEXT, suspend_requested INTEGER DEFAULT 0,
            zero_cu_t4 INTEGER DEFAULT 0, max_attempts INTEGER DEFAULT 0
        );
        CREATE TABLE training_jobs(status TEXT);
    """)
PY
    ip_rollback=0 ip_nginx_challenge='' rollback_nginx=0 rollback_proxy=0 preserve_tmp=0
    source <(sed -n '/^say() /p; /^die() /p; /^saved() /p; /^check_database() {$/,/^}$/p; /^rollback_switched_upgrade() {$/,/^}$/p; /^cleanup() {$/,/^}$/p; /^upgrade() {$/,/^}$/p' "$script" |
      sed 's|/var/backups/colab-nexus-v2|$backup_dir|g')
    require_managed() { :; }
    base_tools() { :; }
    fetch_binary() { :; }
    parent_pid=$BASHPID
    systemctl() {
      printf '%s\n' "$1" >>"$state/ctl-events"
      return 0
    }
    wait_health() {
      if [[ ${upgrade_phase:-} == rolling_back ]]; then
        kill -TERM "$parent_pid"
        return 1
      fi
      return 1
    }
    rollback_database() {
      printf 'rb_db_phase=%s\n' "${upgrade_phase:-}" >>"$state/rb-events"
      return 0
    }
    trap cleanup EXIT INT TERM
    upgrade
  ) >"$state/out" 2>&1 || true
  rb_db_calls=$(grep -c '^rb_db_phase=rolling_back$' "$state/rb-events" || true)
  [[ $rb_db_calls == 1 ]] ||
    { echo "CL64-B10-P1-3 失败：显式回滚阶段未切换为 rolling_back 或遇 SIGTERM 发生了重入回滚（次数=$rb_db_calls）：$(cat "$state/rb-events" 2>/dev/null)" >&2; exit 1; }
  grep -Fq '已跳过重入回滚' "$state/out" ||
    { echo "CL64-B10-P1-3 失败：cleanup() 未按 rolling_back 防重入分支退出：$(cat "$state/out")" >&2; exit 1; }
  echo '通过 CL64-B10-P1-3：显式回滚即刻切 rolling_back 状态，遇中断信号绝不重入二次回滚'
)
