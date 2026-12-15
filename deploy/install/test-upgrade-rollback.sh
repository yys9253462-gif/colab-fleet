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
  if [[ $1 == stop ]]; then
    [[ $scenario != stop-failed ]] || return 1
    rm -f "$state/running"
    return
  fi
  [[ $1 == restart || $1 == start ]] || die '意外的服务操作'
  cp "$app/colab-nexus" "$state/running"
  [[ $(cat "$state/running") == "$tag" ]] || return 0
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
  printf '%s\n' "$tag" > "$tmp/binary"
  printf 'enable_ip() { :; }\n' > "$tmp/install.sh"
  if [[ $scenario == ip ]]; then touch "$conf/ip-https"; fi
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.executescript("""
        CREATE TABLE racer_tasks(status TEXT);
        CREATE TABLE training_jobs(status TEXT);
        CREATE TABLE goose_db_version(version_id INTEGER, is_applied INTEGER);
        INSERT INTO goose_db_version VALUES(34, 1);
        CREATE TABLE records(value TEXT);
        INSERT INTO records VALUES('old');
    """)
PY
  local rc=0
  set +e
  (set -e; upgrade) > "$state/result" 2>&1
  rc=$?
  set -e
  [[ $rc == 1 && $(saved tag) == v1.0.0 ]]
  [[ -f $state/guarded ]] || { echo '新版未通过健康和入口验证前已有恢复许可'; return 1; }
  if [[ $scenario == stop-failed || $scenario == bad-backup || $scenario == unsafe-sidecar ]]; then
    [[ $(cat "$state/events") == $'restart\nstop' && ! -e $state/healthy ]]
    grep -q '未启动旧程序' "$state/result"
  else
    python3 -I - "$data/nexus_v2.db" "$scenario" "$backup_dir"/upgrade-* <<'PY'
from pathlib import Path
import sqlite3, sys
live, scenario, dest = sys.argv[1:]
failed = Path(dest) / "failed-database"
with sqlite3.connect("file:" + live + "?mode=ro", uri=True) as db:
    version, = db.execute("SELECT max(version_id) FROM goose_db_version").fetchone()
    print(f"{scenario} 回滚后迁移号 {version}，预期 34", flush=True)
    assert version == 34
    assert db.execute("SELECT value FROM records").fetchone() == ("new" if scenario == "same" else "old",)
    assert not db.execute("SELECT name FROM sqlite_master WHERE name='upgraded'").fetchall()
if scenario == "same":
    assert not failed.exists()
else:
    for suffix in (("",) if scenario == "clean" else ("", "-wal", "-shm")):
        assert (failed / ("nexus_v2.db" + suffix)).stat().st_size > 0
    with sqlite3.connect("file:" + str(failed / "nexus_v2.db") + "?mode=ro", uri=True) as db:
        assert db.execute("SELECT version_id FROM goose_db_version ORDER BY version_id").fetchall() == ([(33,), (34,)] if scenario == "gap" else [(34,), (35,)])
PY
    [[ $(cat "$state/events") == $'restart\nstop\nstart' && -f $state/healthy ]]
    cmp "$app/colab-nexus" "$conf/tag"
    if [[ $scenario == same ]]; then grep -q '保留当前数据库' "$state/result"
    else grep -q '数据库已恢复' "$state/result"; fi
  fi
  printf '通过 test_upgrade_database_rollback %s\n' "$scenario"
}
for scenario in health ip clean gap same stop-failed bad-backup unsafe-sidecar; do
  test_upgrade_database_rollback "$scenario"
done
