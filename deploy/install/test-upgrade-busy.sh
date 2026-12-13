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
echo '通过：三种在途抢卡、三种在途训练均拦截升级，终态允许备份并通过完整性校验。'
