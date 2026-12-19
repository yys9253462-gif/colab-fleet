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

# S54 P2-03（S2:P1-10 必修升格）：renew 阶段续期刚过期已交权正租约，且复检拦截新建/复活/已解除任务并原子回滚。
test_s54_p2_03_renew_rechecks_and_extends_expired_handed_lease() {
  local now renewed old_lease
  now=$(date +%s)
  renewed=$((now + 300))
  # 路径甲：已交权且租约刚跨过当前秒（0 < suspend_requested <= now）必须成功续期并写入新租约。
  python3 -I - "$data/nexus_v2.db" "$((now - 10))" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("UPDATE training_jobs SET status='completed'")
    db.execute("DELETE FROM racer_tasks")
    db.execute(
        "INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('queued',NULL,NULL,0,0,?,'')",
        (int(sys.argv[2]),),
    )
    db.commit()
PY
  pause_races=renew pause_lease=$renewed check_database
  python3 -I - "$data/nexus_v2.db" "$renewed" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    got = db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()[0]
    assert got == int(sys.argv[2]), f"S54 P2-03 路径甲失败：已交权刚过期租约未续期，库值={got} 期望={sys.argv[2]}"
PY

  # 路径乙：停服前窄窗口新建的不限轮任务（running / suspend_requested=0）必须被 renew 拦截。
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("DELETE FROM racer_tasks")
    db.execute(
        "INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('running','2026-12-15T00:00:00Z',NULL,0,0,0,'old-svc')"
    )
    db.commit()
PY
  if pause_races=renew pause_lease=$renewed check_database >"$work/result" 2>&1; then
    echo 'S54 P2-03 路径乙失败：renew 放行了窄窗口新建的 running/suspend_requested=0 任务' >&2
    exit 1
  fi

  # 路径丙：既有已交权任务 A + 窄窗口新建任务 B 共存时，renew 拦截且事务回滚不得改写任务 A 原租约。
  old_lease=$((now + 60))
  python3 -I - "$data/nexus_v2.db" "$old_lease" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("DELETE FROM racer_tasks")
    db.execute(
        "INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('queued',NULL,NULL,0,0,?,'')",
        (int(sys.argv[2]),),
    )
    db.execute(
        "INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('running','2026-12-15T00:00:00Z',NULL,0,0,0,'old-svc')"
    )
    db.commit()
PY
  if pause_races=renew pause_lease=$renewed check_database >"$work/result" 2>&1; then
    echo 'S54 P2-03 路径丙失败：混合任务下 renew 未拦截未挂起任务' >&2
    exit 1
  fi
  python3 -I - "$data/nexus_v2.db" "$old_lease" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    got = db.execute("SELECT suspend_requested FROM racer_tasks WHERE owner_id=''").fetchone()[0]
    assert got == int(sys.argv[2]), f"S54 P2-03 路径丙失败：renew 拦截后破坏了原任务租约，库值={got} 期望={sys.argv[2]}"
PY

  # 路径丁：已解除挂起（-1）、已复活认领（owner_id 非空）或传入已过期新租约，均不得返回成功。
  python3 -I - "$data/nexus_v2.db" "$((now + 40))" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("DELETE FROM racer_tasks")
    db.execute("INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('queued',NULL,NULL,0,0,-1,'')")
    db.commit()
PY
  if pause_races=renew pause_lease=$renewed check_database >"$work/result" 2>&1; then
    echo 'S54 P2-03 路径丁失败：renew 放行了 suspend_requested=-1 的非挂起任务' >&2
    exit 1
  fi
  python3 -I - "$data/nexus_v2.db" "$((now + 40))" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("DELETE FROM racer_tasks")
    db.execute(
        "INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('queued','2026-12-15T00:00:00Z',NULL,0,0,?,'revived-svc')",
        (int(sys.argv[2]),),
    )
    db.commit()
PY
  if pause_races=renew pause_lease=$renewed check_database >"$work/result" 2>&1; then
    echo 'S54 P2-03 路径丁失败：renew 放行了已被认领(owner_id 非空)的任务' >&2
    exit 1
  fi
  python3 -I - "$data/nexus_v2.db" "$((now + 40))" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("DELETE FROM racer_tasks")
    db.execute(
        "INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('queued',NULL,NULL,0,0,?,'')",
        (int(sys.argv[2]),),
    )
    db.commit()
PY
  if pause_races=renew pause_lease=$((now - 5)) check_database >"$work/result" 2>&1; then
    echo 'S54 P2-03 路径丁失败：renew 接受了已过期的目标租约' >&2
    exit 1
  fi

  # 路径戊：全空闲无 eligible 任务时 renew 正常放行。
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("DELETE FROM racer_tasks")
    db.commit()
PY
  pause_races=renew pause_lease=$renewed check_database
  echo '通过：S54 P2-03 renew 阶段续期刚过期已交权正租约并复检拦截未挂起/复活任务。'
}
test_s54_p2_03_renew_rechecks_and_extends_expired_handed_lease

# S55-P1-40（M27-03）：check_database 的 renew 阶段须显式 BEGIN IMMEDIATE 并在提交后提前返回，
# 消除锁外二次只读复检窗口导致的“新租约已留库但返回失败、上层回退旧租约致释放脱钩”故障。
test_s55_m27_03_renew_early_return_and_begin_immediate() {
  local now old_lease new_lease
  now=$(date +%s)
  old_lease=$((now + 60))
  new_lease=$((now + 360))

  # 准备：仅存在已交权挂起不限轮任务，无任何阻塞项。
  python3 -I - "$data/nexus_v2.db" "$old_lease" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("UPDATE training_jobs SET status='completed'")
    db.execute("DELETE FROM racer_tasks")
    db.execute(
        "INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('queued',NULL,NULL,0,0,?,'')",
        (int(sys.argv[2]),),
    )
    db.commit()
PY

  # 场景甲：在子壳中包装 python3 挂钩 sqlite3.connect，仅当 renew 写提交后仍再次打开 mode=ro 做锁外二次复检时，
  # 模拟旧服务在释放写锁后的窄窗口写入新训练任务；验证新代码直接提前返回且使用 BEGIN IMMEDIATE，零脱钩。
  rm -f "$work/m2703_trace.txt"
  local rc=0
  set +e
  (
    set -euo pipefail
    python3() {
      local py_args=()
      while (($#)); do
        if [[ $1 == - ]]; then shift; break; fi
        py_args+=("$1")
        shift
      done
      local src_code
      src_code=$(cat)
      command python3 "${py_args[@]}" - "$work/m2703_trace.txt" "$data/nexus_v2.db" "$src_code" "$@" <<'WRAPPER'
import sqlite3, sys

trace_path, db_path, code = sys.argv[1], sys.argv[2], sys.argv[3]
sys.argv = ["-"] + sys.argv[4:]
real_connect = sqlite3.connect
state = {"saw_rw": False, "ro_after_rw": 0, "begin_immediate": False}

class TracingConn(sqlite3.Connection):
    def execute(self, sql, *args, **kwargs):
        if isinstance(sql, str) and "BEGIN IMMEDIATE" in sql.upper():
            state["begin_immediate"] = True
        return super().execute(sql, *args, **kwargs)

def hooked_connect(target, *args, **kwargs):
    t = str(target)
    if "mode=rw" in t:
        state["saw_rw"] = True
        kwargs.setdefault("factory", TracingConn)
    elif "mode=ro" in t and state["saw_rw"]:
        state["ro_after_rw"] += 1
        # 复现旧服务在写事务提交释放写锁后、锁外二次只读复检前写入阻塞任务的真实窗口。
        with real_connect(db_path) as inj:
            inj.execute("INSERT INTO training_jobs(status) VALUES ('training')")
            inj.commit()
    return real_connect(target, *args, **kwargs)

sqlite3.connect = hooked_connect
try:
    exec(compile(code, "<check_database>", "exec"), {"__name__": "__main__"})
finally:
    with open(trace_path, "w", encoding="utf-8") as f:
        f.write(f"ro_after_rw={state['ro_after_rw']}\nbegin_immediate={int(state['begin_immediate'])}\n")
WRAPPER
    }
    pause_races=renew pause_lease=$new_lease check_database
  ) >"$work/m2703_result" 2>&1
  rc=$?
  set -e

  if [[ $rc != 0 ]]; then
    echo "S55 M27-03 场景甲失败：renew 提交新租约后未提前返回，锁外二次只读复检导致失败与租约脱钩（rc=$rc）：" >&2
    cat "$work/m2703_result" >&2
    cat "$work/m2703_trace.txt" >&2 || true
    python3 -I - "$data/nexus_v2.db" <<'PY' >&2
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    print("当前库中 suspend_requested =", db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()[0])
PY
    exit 1
  fi
  grep -Fxq 'ro_after_rw=0' "$work/m2703_trace.txt" ||
    { echo "S55 M27-03 失败：renew 提交后仍发起了锁外二次只读复检：$(cat "$work/m2703_trace.txt")" >&2; exit 1; }
  grep -Fxq 'begin_immediate=1' "$work/m2703_trace.txt" ||
    { echo "S55 M27-03 失败：renew 写事务未显式使用 BEGIN IMMEDIATE：$(cat "$work/m2703_trace.txt")" >&2; exit 1; }
  python3 -I - "$data/nexus_v2.db" "$new_lease" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    got = db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()[0]
    assert got == int(sys.argv[2]), f"S55 M27-03 失败：renew 成功后租约未更新，库值={got} 期望={sys.argv[2]}"
PY

  # 场景乙：renew 事务内发现训练阻塞项（先过初检后在写事务内出现）必须原子回滚保留原租约，不留脏租约。
  python3 -I - "$data/nexus_v2.db" "$old_lease" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("DELETE FROM training_jobs")
    db.execute("INSERT INTO training_jobs(status) VALUES ('completed')")
    db.execute("DELETE FROM racer_tasks")
    db.execute(
        "INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id) VALUES ('queued',NULL,NULL,0,0,?,'')",
        (int(sys.argv[2]),),
    )
    db.commit()
PY
  set +e
  (
    set -euo pipefail
    python3() {
      local py_args=()
      while (($#)); do
        if [[ $1 == - ]]; then shift; break; fi
        py_args+=("$1")
        shift
      done
      local src_code
      src_code=$(cat)
      command python3 "${py_args[@]}" - "$data/nexus_v2.db" "$src_code" "$@" <<'WRAPPER'
import sqlite3, sys
db_path, code = sys.argv[1], sys.argv[2]
sys.argv = ["-"] + sys.argv[3:]
real_connect = sqlite3.connect
injected = False
def hooked_connect(target, *args, **kwargs):
    global injected
    if "mode=rw" in str(target) and not injected:
        injected = True
        # 在首次只读初检与 renew 写事务之间插入阻塞训练任务，验证 BEGIN IMMEDIATE 事务内复检与原子回滚。
        with real_connect(db_path) as inj:
            inj.execute("INSERT INTO training_jobs(status) VALUES ('training')")
            inj.commit()
    return real_connect(target, *args, **kwargs)
sqlite3.connect = hooked_connect
exec(compile(code, "<check_database>", "exec"), {"__name__": "__main__"})
WRAPPER
    }
    pause_races=renew pause_lease=$new_lease check_database
  ) >"$work/m2703_rollback" 2>&1
  rc=$?
  set -e
  if [[ $rc == 0 ]]; then
    echo 'S55 M27-03 场景乙失败：renew 写事务内出现阻塞任务时未拦截' >&2; exit 1
  fi
  python3 -I - "$data/nexus_v2.db" "$old_lease" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    got = db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()[0]
    assert got == int(sys.argv[2]), f"S55 M27-03 场景乙失败：renew 事务回滚后原租约被破坏，库值={got} 期望={sys.argv[2]}"
    db.execute("DELETE FROM training_jobs")
    db.execute("INSERT INTO training_jobs(status) VALUES ('completed')")
    db.commit()
PY
  echo '通过：S55 M27-03 renew 阶段显式 BEGIN IMMEDIATE 并在提交后提前返回，消除二次只读复检租约脱钩窗口。'
}
test_s55_m27_03_renew_early_return_and_begin_immediate

# S55-P1-41（X2-01）：升级门禁 check_database 须用 json.loads 精确拦截当前运行模式（降级路径跨全模式）下
# 无心跳未闭合 Claims 或非空 ManualEndpoint 的 cancelled/succeeded 留置任务，避免已全闭合线索假阳性。
test_s55_x2_01_upgrade_blocks_unhearted_review_claims() {
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("CREATE TABLE IF NOT EXISTS system_settings(key TEXT PRIMARY KEY, value_json TEXT)")
    cols = {row[1] for row in db.execute("PRAGMA table_info(racer_tasks)")}
    if "mode" not in cols:
        db.execute("ALTER TABLE racer_tasks ADD COLUMN mode TEXT DEFAULT 'live'")
    db.execute("UPDATE training_jobs SET status='completed'")
    db.execute("DELETE FROM racer_tasks")
    db.execute("DELETE FROM system_settings")
    db.commit()
PY

  seed_case() {
    local active_setting=$1 row_mode=$2 row_status=$3 row_owner=$4 review_json=$5 finished_at=${6:-}
    python3 -I - "$data/nexus_v2.db" "$active_setting" "$row_mode" "$row_status" "$row_owner" "$review_json" "$finished_at" <<'PY'
import sqlite3, sys
db_path, active_setting, row_mode, row_status, row_owner, review_json, finished_at = sys.argv[1:8]
with sqlite3.connect(db_path) as db:
    db.execute("DELETE FROM system_settings")
    if active_setting:
        db.execute("INSERT INTO system_settings(key, value_json) VALUES ('runtime_mode', ?)", (active_setting,))
    db.execute("DELETE FROM racer_tasks")
    db.execute(
        """INSERT INTO racer_tasks(status,mode,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id,review_json)
           VALUES (?,?,NULL,?,0,0,0,?,?)""",
        (row_status, row_mode, finished_at or None, row_owner, review_json),
    )
    db.commit()
PY
  }

  local open_claim='{"Accounts":{"acc-1":{"Claims":[{"Kind":"cli","Name":"sess-x201","Resolved":false}]}}}'
  local implicit_open_claim='{"Accounts":{"acc-1":{"Claims":[{"Kind":"cli","Name":"sess-x201-b"}]}}}'
  local manual_ep='{"Accounts":{"acc-1":{"ManualEndpoint":"m-s-manual-x201"}}}'
  local resolved_claim='{"Accounts":{"acc-1":{"Claims":[{"Kind":"cli","Name":"sess-done","Resolved":true}]}}}'
  local malformed_json='{broken-review-json'

  # 1) 同模式（优先读 system_settings.runtime_mode="live"）下，cancelled/succeeded 无心跳未闭合 Claims 与 ManualEndpoint 均须拦截。
  for st in cancelled succeeded; do
    for payload in "$open_claim" "$implicit_open_claim" "$manual_ep" "$malformed_json"; do
      seed_case '"live"' live "$st" '' "$payload"
      if check_database >"$work/x201_out" 2>&1; then
        echo "S55 X2-01 失败：check_database 漏过同模式无心跳留置任务（status=$st payload=$payload）" >&2
        exit 1
      fi
      grep -q '存在进行中的抢卡' "$work/x201_out"
      if pause_races=preflight check_database >"$work/x201_out" 2>&1; then
        echo "S55 X2-01 失败：preflight 漏过同模式无心跳留置任务（status=$st payload=$payload）" >&2
        exit 1
      fi
    done
  done

  # 2) system_settings 缺失时回落 mode 变量（或 saved mode）：当前模式 simulation 拦截 simulation 留置、放行 live 已交权无心跳留置。
  seed_case '' simulation cancelled '' "$open_claim"
  if mode=simulation check_database >"$work/x201_out" 2>&1; then
    echo 'S55 X2-01 失败：回落 simulation 模式时未拦截同模式留置任务' >&2
    exit 1
  fi
  seed_case '"simulation"' live cancelled '' "$open_claim"
  mode=simulation check_database || { echo 'S55 X2-01 失败：正常升级误拦了另一模式已交权无心跳留置任务' >&2; exit 1; }

  # 3) 另一模式仍未交权（owner_id 非空）仍必须拦截。
  seed_case '"simulation"' live cancelled 'worker-live-1' "$open_claim"
  if mode=simulation check_database >"$work/x201_out" 2>&1; then
    echo 'S55 X2-01 失败：跨模式仍未交权留置任务被放行' >&2
    exit 1
  fi

  # 4) 版本降级路径（check_all_modes=1）必须跨全模式拦截另一模式无心跳留置任务。
  seed_case '"simulation"' live succeeded '' "$manual_ep"
  if mode=simulation check_all_modes=1 check_database >"$work/x201_out" 2>&1; then
    echo 'S55 X2-01 失败：版本降级路径（check_all_modes=1）未跨全模式拦截另一模式无心跳留置任务' >&2
    exit 1
  fi

  # 5) 所有 Claims 均已闭合（Resolved=true）且无 ManualEndpoint/Owned 时必须放行，绝不产生假阳性。
  seed_case '"live"' live cancelled '' "$resolved_claim"
  check_database || { echo 'S55 X2-01 失败：已全闭合 Claims 触发了假阳性拦截' >&2; exit 1; }

  # 6) 写入终态 finished_at 后正常放行。
  seed_case '"live"' live cancelled '' "$open_claim" '2026-12-17T00:00:00Z'
  check_database || { echo 'S55 X2-01 失败：已写终态的记录被误拦截' >&2; exit 1; }

  # 7) 核验 install.sh 的 upgrade() 存在版本降级跨全模式检查标记逻辑。
  grep -q 'check_all_modes=1' "$script" ||
    { echo 'S55 X2-01 失败：upgrade() 缺少版本降级设置 check_all_modes=1 的门禁联动' >&2; exit 1; }

  echo '通过：S55 X2-01 升级门禁精确解析 review_json，按运行模式/降级路径拦截无心跳未闭合留置且无全闭合假阳性。'
}
test_s55_x2_01_upgrade_blocks_unhearted_review_claims

# S62-3（P1-04 & P2-02）：stopped 阶段命中阻塞原子回滚不泄新租约、含空格 "Owned": { 与 inspect_review_json 100% 对齐、renew 提交后 after_info 失败退出码 42。
test_s62_lease_safety_and_spaced_owned() {
  # 1) 含空格 {"Owned": {"ep": "m-s-1"}} 在 phase=approved（跳过前置 check_blockers）下必须被 eligible_sql 排除，绝不得被改写为 -1！
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("UPDATE training_jobs SET status='completed'")
    db.execute("DELETE FROM racer_tasks")
    db.execute(
        """INSERT INTO racer_tasks(status,mode,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id,review_json)
           VALUES ('queued','live',NULL,NULL,0,0,9999999999,'','{"Owned": {"ep": "m-s-spaced"}}')"""
    )
    db.commit()
PY
  pause_races=approved check_database || { echo 'S62-3 失败：approved 执行异常' >&2; exit 1; }
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect("file:" + sys.argv[1] + "?mode=ro", uri=True) as db:
    val, = db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()
    assert val == 9999999999, f"S62-3 失败：含空格 Owned 在 approved 阶段被 eligible_sql 误纳入 UPDATE，suspend_requested={val}"
PY
  if pause_races=request pause_lease=$(( $(date +%s) + 300 )) check_database >"$work/s62_owned.log" 2>&1; then
    echo 'S62-3 失败：含空格 {"Owned": { 的待补登记胜卡未被拦截' >&2
    exit 1
  fi

  # 2) stopped 阶段：库内仅有已交权 -1 的可挂起任务，同时存在 training_jobs='training' 阻塞项时，
  #    必须原子回滚，绝不把 -1 泄漏成正租约！
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("DELETE FROM racer_tasks")
    db.execute("DELETE FROM training_jobs")
    db.execute(
        """INSERT INTO racer_tasks(status,mode,owner_heartbeat_at,finished_at,max_attempts,zero_cu_t4,suspend_requested,owner_id,review_json)
           VALUES ('queued','live',NULL,NULL,0,0,-1,'','')"""
    )
    db.execute("INSERT INTO training_jobs(status) VALUES ('training')")
    db.commit()
PY
  local new_lease=$(( $(date +%s) + 300 ))
  if pause_races=stopped pause_lease=$new_lease check_database >"$work/s62_stopped.log" 2>&1; then
    echo 'S62-3 失败：stopped 阶段命中训练阻塞未被拦截' >&2
    exit 1
  fi
  python3 -I - "$data/nexus_v2.db" <<'PY'
import sqlite3, sys
with sqlite3.connect("file:" + sys.argv[1] + "?mode=ro", uri=True) as db:
    val, = db.execute("SELECT suspend_requested FROM racer_tasks").fetchone()
    assert val == -1, f"S62-3 失败：stopped 阶段遇阻塞未原子回滚，泄漏新正租约 suspend_requested={val}"
PY

  # 3) 源码级检查 renew_pause_lease 对退出码 42（已提交新租约但 after_info 失败）不再盲目回退旧租约。
  python3 -I - "$script" <<'PY'
import pathlib, sys
text = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
assert "sys.exit(42)" in text or "os._exit(42)" in text, "S62-3 失败：check_database 未对提交后 after_info 失败区分退出码 42"
block = text.split("renew_pause_lease() {", 1)[1].split("pause_lease=$(python3", 1)[0]
assert "42" in block, "S62-3 失败：renew_pause_lease 未根据退出码 42 保护已提交新租约"
PY
  echo '通过：S62-3 含空格 Owned 精准排除、stopped 阻塞原子回滚防泄漏租约、renew_pause_lease 退出码 42 防脱钩。'
}
test_s62_lease_safety_and_spaced_owned
