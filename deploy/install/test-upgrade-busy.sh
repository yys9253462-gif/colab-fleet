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

# WAL 模式下测试精确租约写入、阻塞退回自动释放，以及 pause_races=release 精准区分已交权(-1)与仍在跑(0)。
python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("PRAGMA journal_mode=WAL")
    db.execute("DELETE FROM racer_tasks")
    db.execute("INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('queued',NULL,NULL,0,0,0,'')")
    db.execute("INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('running','2026-12-15T00:00:00Z',NULL,0,0,0,'worker-1')")
    db.execute("INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('cancelled',NULL,'2026-12-15T00:00:00Z',0,0,9999999999,'')")
    db.commit()
PY
lease=4102444800
python3 -I - "$data/nexus_v2.db" "$lease" <<'PY' &
import sqlite3, sys, time
lease = int(sys.argv[2])
with sqlite3.connect(sys.argv[1]) as db:
    for _ in range(200):
        rows = db.execute("SELECT suspend_requested FROM racer_tasks WHERE owner_id='worker-1'").fetchall()
        if rows and rows[0][0] == lease:
            # 模拟挂起期间新起训练任务导致门禁在交权后拦截，同时将 worker-1 置为已交权。
            db.execute("UPDATE racer_tasks SET status='queued',owner_id='',owner_heartbeat_at=NULL WHERE owner_id='worker-1'")
            db.execute("UPDATE training_jobs SET status='training'")
            db.commit()
            break
        time.sleep(.05)
PY
race_pid=$!
if pause_races=request pause_lease=$lease check_database >"$work/result" 2>&1; then
  echo '挂起期间并发新起训练任务应拦截并释放租约' >&2
  exit 1
fi
wait "$race_pid"
python3 -I - "$data/nexus_v2.db" "$lease" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    vals = [row[0] for row in db.execute("SELECT suspend_requested FROM racer_tasks ORDER BY rowid").fetchall()]
    assert vals == [-1, -1, 9999999999], f"阻塞退出未按精确租约释放挂起：{vals}"
    # 再测 pause_races=release：已交权置 -1，仍在跑置 0，其他租约不动。
    db.execute("UPDATE training_jobs SET status='completed'")
    db.execute("DELETE FROM racer_tasks")
    db.execute("INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('queued',NULL,NULL,0,0,?,'')", (int(sys.argv[2]),))
    db.execute("INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('running','2026-12-15T00:00:00Z',NULL,0,0,?,'worker-2')", (int(sys.argv[2]),))
    db.execute("INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('queued',NULL,NULL,0,0,9999999999,'')")
    db.commit()
PY
pause_races=release pause_lease=$lease check_database
python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    vals = [row[0] for row in db.execute("SELECT suspend_requested FROM racer_tasks ORDER BY rowid").fetchall()]
    assert vals == [-1, 0, 9999999999], f"release 阶段未精确释放租约：{vals}"
PY
echo '通过：WAL 模式下阻塞退出与 release 均按精确租约释放（已交权 -1，仍在跑 0）。'

# 首胜入池后仍带执行者心跳的收尾中任务（succeeded 且 finished_at 为空）必须拦截升级，终态落盘后放行。
python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("DELETE FROM racer_tasks")
    db.execute("INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('succeeded','2026-12-15T00:00:00Z',NULL,0,0,0,'worker-win')")
    db.commit()
PY
if check_database >"$work/result" 2>&1; then echo '升级门禁漏过首胜后仍在收尾的抢卡任务'; exit 1; fi
grep -q '存在进行中的抢卡' "$work/result"
if pause_races=preflight check_database >"$work/result" 2>&1; then echo 'preflight 阶段漏过首胜后仍在收尾的抢卡任务'; exit 1; fi
grep -q '存在进行中的抢卡' "$work/result"
python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("UPDATE racer_tasks SET finished_at='2026-12-15T00:01:00Z'")
    db.commit()
PY
pause_races=preflight check_database

# 存在 review_json 列时，任何未写终态且含待补登记胜卡（"Owned":{）的抢卡任务均必须拦截升级（含无心跳手停态与看似已挂起队列态）。
python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("ALTER TABLE racer_tasks ADD COLUMN review_json TEXT")
    db.execute("DELETE FROM racer_tasks")
    db.execute("""INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id,review_json)
        VALUES ('cancelled',NULL,NULL,0,0,0,'','{"Owned":{"endpoint":"https://x"}}')""")
    db.commit()
PY
if check_database >"$work/result" 2>&1; then echo '升级门禁漏过无心跳待补登记胜卡任务'; exit 1; fi
grep -q '存在进行中的抢卡' "$work/result"
if pause_races=preflight check_database >"$work/result" 2>&1; then echo 'preflight 阶段漏过无心跳待补登记胜卡任务'; exit 1; fi
grep -q '存在进行中的抢卡' "$work/result"

python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("DELETE FROM racer_tasks")
    db.execute("""INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id,review_json)
        VALUES ('queued',NULL,NULL,0,0,4102444800,'','{"Owned":{"endpoint":"https://x"}}')""")
    db.commit()
PY
if pause_races=preflight check_database >"$work/result" 2>&1; then echo 'preflight 阶段漏过队列态待补登记胜卡任务'; exit 1; fi
grep -q '存在进行中的抢卡' "$work/result"
if pause_races=verify check_database >"$work/result" 2>&1; then echo 'verify 阶段漏过队列态待补登记胜卡任务'; exit 1; fi
grep -q '存在进行中的抢卡' "$work/result"

# 写入终态后应正常放行升级检查。
python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("UPDATE racer_tasks SET status='cancelled', finished_at='2026-12-15T00:02:00Z'")
    db.commit()
PY
pause_races=preflight check_database
echo '通过：首胜后延迟收尾与待补登记胜卡均严格拦截升级，写入终态后放行。'

# S53 P1-10：收尾等待后续期租约；停旧服务后的最终快照认可已交权（含 -1）的挂起任务并统一刷新为当前租约。
python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys, time
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("UPDATE training_jobs SET status='completed'")
    db.execute("DELETE FROM racer_tasks")
    db.execute("INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('queued',NULL,NULL,0,0,?,'')", (int(time.time()) + 5,))
    db.commit()
PY
renewed=$(( $(date +%s) + 300 ))
pause_races=renew pause_lease=$renewed check_database
python3 -I - "$data/nexus_v2.db" "$renewed" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    got = db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()[0]
    assert got == int(sys.argv[2]), f"S53 收尾后未续期挂起租约：{got}"
    # 升级开始后才新建、被旧服务停机挂起为 -1 的任务。
    db.execute("UPDATE racer_tasks SET suspend_requested=-1")
    db.commit()
PY
rm -f -- "$work/stopped.db"
if ! pause_races=stopped pause_lease=$renewed check_database "$work/stopped.db" >"$work/result" 2>&1; then
  cat "$work/result" >&2; echo 'S53 停服后的最终快照误判已交权的挂起任务' >&2; exit 1
fi
[[ -s $work/stopped.db ]] || { echo 'S53 停服后未生成最终快照' >&2; exit 1; }
python3 -I - "$data/nexus_v2.db" "$work/stopped.db" "$renewed" <<'PY'
import sqlite3, sys
for path in sys.argv[1:3]:
    with sqlite3.connect(path) as db:
        got = db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()[0]
        assert got == int(sys.argv[3]), f"S53 停服后未把已交权任务刷新为当前租约：{path} {got}"
    with sqlite3.connect(sys.argv[1]) as db:
        db.execute("UPDATE racer_tasks SET status='running',owner_id='worker-3',suspend_requested=0")
        db.commit()
PY
if pause_races=stopped pause_lease=$renewed check_database "$work/stopped2.db" >"$work/result" 2>&1; then
  echo 'S53 停服后仍有未交权任务时不能放行' >&2; exit 1
fi
grep -q '^  elif ! pause_races=stopped check_database "$dest/nexus_v2.db"; then$' "$script" ||
  { echo 'S53 停旧服务后的最终快照必须使用 stopped 阶段' >&2; exit 1; }
echo '通过：S53 收尾后续期租约，停服后最终快照认可已交权任务并刷新租约。'
