#!/usr/bin/env bash
# 用临时 SQLite 调用实际的升级门禁，无需 root 或正在运行的服务。
set -euo pipefail
script=$(realpath "${1:-$(dirname "$0")/../../install.sh}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
data=$work
source <(sed -n '/^check_database() {$/,/^}$/p' "$script")

fixture() {
  python3 - "$data/nexus_v2.db" "$1" "$2" <<'PY'
import sqlite3, sys

with sqlite3.connect(sys.argv[1]) as db:
    for table, status in zip(("racer_tasks", "training_jobs"), sys.argv[2:]):
        db.execute(f"CREATE TABLE IF NOT EXISTS {table}(status TEXT)")
        db.execute(f"DELETE FROM {table}")
        db.execute(f"INSERT INTO {table}(status) VALUES (?)", (status,))
PY
}

blocked() {
  fixture "$1" "$2"
  if check_database "$work/blocked-backup.db" >"$work/result" 2>&1; then
    echo "门禁漏过活动任务：抢卡=$1 训练=$2" >&2
    return 1
  fi
  grep -Fq '存在进行中的抢卡或训练任务' "$work/result"
  [[ ! -e $work/blocked-backup.db ]]
}

for racer in pending running queued; do blocked "$racer" completed; done
for training in preparing training saving; do blocked succeeded "$training"; done
python3 - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("CREATE TABLE recipe_deployments(status TEXT)")
    db.execute("INSERT INTO recipe_deployments VALUES ('starting')")
PY
fixture succeeded completed
if check_database >"$work/result" 2>&1; then echo '门禁漏过正在启动的模型'; exit 1; fi
grep -q '部署' "$work/result"
python3 - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("UPDATE recipe_deployments SET status = 'running'")
PY
for racer in succeeded cancelled failed; do
  fixture "$racer" completed
  check_database
done
check_database "$work/backup.db"
python3 - "$work/backup.db" <<'PY'
import sqlite3, sys

with sqlite3.connect("file:" + sys.argv[1] + "?mode=ro", uri=True) as db:
    assert db.execute("PRAGMA integrity_check").fetchone() == ("ok",)
    assert db.execute("SELECT status FROM racer_tasks").fetchone() == ("failed",)
PY
# 核验 python3 -I 隔离模式忽略恶意 PYTHONPATH，且打开前拒绝数据库及备份目标为符号链接。
mkdir -p "$work/poison"
printf 'raise RuntimeError("poisoned sqlite3 imported")\n' >"$work/poison/sqlite3.py"
PYTHONPATH="$work/poison" check_database
mv "$data/nexus_v2.db" "$data/real.db"
ln -s "$data/real.db" "$data/nexus_v2.db"
if check_database >"$work/result" 2>&1; then echo '门禁未拦截符号链接数据库路径'; exit 1; fi
grep -q '符号链接' "$work/result"
rm -f "$data/nexus_v2.db"
mv "$data/real.db" "$data/nexus_v2.db"
ln -s "$work/backup.db" "$work/backup-link.db"
if check_database "$work/backup-link.db" >"$work/result" 2>&1; then echo '门禁未拦截符号链接备份路径'; exit 1; fi
grep -q '符号链接' "$work/result"
# 15-F-09：拦截父目录符号链接、WAL/SHM/journal 伴生文件符号链接及硬链接数据库。
mkdir -p "$work/real-data"
cp "$data/nexus_v2.db" "$work/real-data/nexus_v2.db"
ln -s "$work/real-data" "$work/linked-data"
if data="$work/linked-data" check_database >"$work/result" 2>&1; then echo '门禁未拦截符号链接数据父目录'; exit 1; fi
grep -q '符号链接' "$work/result"
printf 'sidecar' >"$work/side-target"
for ext in -wal -shm -journal; do
  ln -s "$work/side-target" "$data/nexus_v2.db$ext"
  if check_database >"$work/result" 2>&1; then echo "门禁未拦截伴生符号链接 $ext"; exit 1; fi
  grep -q '符号链接' "$work/result"
  rm -f "$data/nexus_v2.db$ext"
done
ln "$data/nexus_v2.db" "$work/hardlink.db"
if check_database >"$work/result" 2>&1; then echo '门禁未拦截硬链接数据库'; exit 1; fi
rm -f "$work/hardlink.db"
ln -s "$work/side-target" "$work/backup2.db-wal"
if check_database "$work/backup2.db" >"$work/result" 2>&1; then echo '门禁未拦截备份伴生符号链接'; exit 1; fi
grep -q '符号链接' "$work/result"
rm -f "$work/backup2.db-wal"
echo '通过：三种在途抢卡、三种在途训练、部署任务、父目录与 WAL/SHM 伴生文件符号链接及硬链接均拦截升级。'

# 取消后仍需等待分配和释放回执，不能在写入终态前升级。
python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3,sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("ALTER TABLE racer_tasks ADD COLUMN owner_heartbeat_at TEXT")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN finished_at TEXT")
    db.execute("UPDATE racer_tasks SET status='cancelled', owner_heartbeat_at='2026-12-15T00:00:00Z'")
PY
if check_database >"$work/result" 2>&1; then echo '升级门禁漏过仍在收尾的任务'; exit 1; fi
grep -q '存在进行中的抢卡' "$work/result"

# 升级仅挂起可恢复的无限任务。由隔离写入者模拟面板完成收尾的确认回执。
python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3,sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("ALTER TABLE racer_tasks ADD COLUMN max_attempts INTEGER DEFAULT 0")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN zero_cu_t4 INTEGER DEFAULT 0")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN suspend_requested INTEGER DEFAULT 0")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN owner_id TEXT DEFAULT 'test'")
    db.execute("UPDATE racer_tasks SET status='running'")
PY
if check_database >"$work/result" 2>&1; then echo '非升级操作不能挂起无限任务'; exit 1; fi
pause_races=preflight check_database
python3 -I - "$data/nexus_v2.db" <<'PY' &
import sqlite3,sys,time
with sqlite3.connect(sys.argv[1]) as db:
    for _ in range(200):
        if db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()[0] > time.time():
            db.execute("UPDATE racer_tasks SET status='queued',owner_id='',owner_heartbeat_at=NULL")
            break
        time.sleep(.05)
    else:
        sys.exit("没有收到停止派发请求")
PY
updater=$!
pause_races=request check_database
wait "$updater"
pause_races=verify check_database "$work/paused.db"
python3 -I - "$work/paused.db" <<'PY'
import sqlite3,sys,time
with sqlite3.connect(sys.argv[1]) as db:
    assert db.execute("SELECT status,owner_id FROM racer_tasks").fetchone()==("queued","")
    assert db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()[0] > time.time()
PY
echo '通过：无限任务等待收尾回执后再备份，保留恢复参数。'
pause_races=approved check_database
python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3,sys
with sqlite3.connect(sys.argv[1]) as db:
    assert db.execute("SELECT status,owner_id,suspend_requested FROM racer_tasks").fetchone()==("queued","",-1)
PY
echo '通过：验证通过后发出恢复许可。'
