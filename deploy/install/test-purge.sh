#!/usr/bin/env bash
# 仅用当前普通用户的临时目录与命令替身。禁止以宿主 root 身份执行清理测试。
set -euo pipefail
((EUID != 0)) || { echo '需要普通用户运行本测试' >&2; exit 1; }
src=$(realpath "${1:-$(dirname "$0")/../../install.sh}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$work"
export HOME=$work TERM=dumb
grep -q '^purge_install() {' "$src" || { echo '失败：没有彻底卸载入口'; exit 1; }

# 只提取待测函数，替换绝对路径。用本地普通用户 UID 代替安装器所在系统的 root。
{
  sed -n '/^ip_settings() {$/,/^ip_ready() {$/ { /^ip_ready()/!p; }; /^public_ipv4() {$/,/^}$/p; /^read_ip_settings() {$/,/^}$/p; /^valid_port() /p' "$src"
  sed -n '/^check_database() {$/,/^}$/p; /^remove_install() {$/,/^}$/p; /^purge_[a-z_]*() {$/,/^}$/p; /^confirm_purge() {$/,/^}$/p; /^disable_panel_updates() {$/,/^}$/p; /^managed() /p; /^require_managed() /p; /^saved() /p; /^ask() /p; /^say() /p; /^die() /p' "$src"
} | sed -e "s|/var/lib/colab-nexus-v2|$work/lab/data|g" \
    -e "s|/var/backups/colab-nexus-v2|$work/lab/backups|g" \
    -e "s|/opt/colab-nexus-v2|$work/lab/app|g" \
    -e "s|/etc/colab-nexus-v2|$work/lab/conf|g" \
    -e "s|/run/colab-fleet-update|$work/lab/run|g" \
    -e "s|/var/lib/colab-fleet-updater|$work/lab/updater|g" > functions
bash -n functions
mkdir -p bin
# 即使宿主有同名命令，也不允许操作真实服务和用户。
for tool in userdel groupdel systemctl service usermod pkill killall; do
  printf '#!/bin/sh\nexit 99\n' >"bin/$tool"
  chmod 700 "bin/$tool"
done
cat >case.sh <<'CASE'
set -euo pipefail
base=$PWD/lab
data=$base/data app=$base/app conf=$base/conf backup_dir=$base/backups
retained_marker=$base/data-retained retained_mode=$base/data-retained-mode
purge_state=$retained_marker.purging
update_run=$base/run update_state=$base/updater update_unit=$base/update
update_tmpfiles=$base/update.conf menu_cmd=$base/bin/colab-fleet unit=$base/panel.service
ip_unit=$unit.d/60-colab-fleet-ip.conf ip_dir=$app/ip-https ip_rollback=0
ip_renew_unit=$base/colab-fleet-ip-renew ip_acme_dir=$conf/ip-acme
user=colab-nexus-svc service=colab-nexus-v2.service
marker='星穹算力台 VPS 安装器 1'
action=$1 interactive=1 dry=0 retained=0 danger='' reset=''
[[ -f $conf/managed ]] || retained=1
source ./functions
systemctl() {
  case $1 in
    disable)
      echo "$*" >>events
      [[ $* != *"$service" || ! -e refuse-stop ]] || return 1
      [[ $* != *"$service" ]] || touch stopped
      if [[ $* == *"$service" && -f race ]]; then
        python3 -c "import sqlite3; db=sqlite3.connect('lab/data/nexus_v2.db');db.execute(\"INSERT INTO racer_tasks VALUES('pending')\");db.commit()"
      fi;;
    stop)
      [[ $2 == colab-fleet-update.service && -f stopped && ! -e refuse-update-stop ]] || return 1
      echo "$*" >>events
      echo 'stop-post' >"$update_state/status.json";;
    daemon-reload) :;;
    show)
      if [[ $* == *LoadState* ]]; then
        if [[ -e $unit || -e foreign ]]; then echo loaded; else echo not-found; fi
      elif [[ $* == *FragmentPath* ]]; then echo "$unit"
      elif [[ $* == *User* ]]; then echo "$user"
      elif [[ $* == *ExecStart* ]]; then echo "{ path=$app/colab-nexus ; argv[]=$app/colab-nexus serve ; }"
      elif [[ $* == *ActiveState* ]]; then echo inactive
      else return 1; fi;;
    is-active) [[ ! -e stopped && -e $unit ]];;
    *) return 1;;
  esac
}
proxy_transaction() { [[ $1 == remove ]] && echo 'proxy removed' >>events; }
getent() {
  case "$1" in
    passwd)
      [[ ! -e deleted ]] || return 2
      echo "$user:x:827:827:fixture:$(if [[ -e wrong-home ]]; then echo /home/other; else echo "$data"; fi):/usr/sbin/nologin";;
    group) [[ ! -e group-deleted ]] || return 2; echo "$user:x:827:";;
    *) return 1;;
  esac
}
stat() {
  if [[ $1 == -c && $2 == %u ]]; then
    if [[ ${!#} == "$data" ]]; then echo 827; else echo 0; fi
  else command stat "$@"; fi
}
userdel() { [[ $# == 1 && $1 == "$user" && ! -e refuse-user && ! -e $unit ]] || return 1; touch deleted; }
groupdel() { [[ $1 == "$user" && -f deleted && ! -e refuse-group ]] || return 1; touch group-deleted; }
case $action in
  fixture-ip) public_port=8443; mkdir "$unit.d" "$ip_dir"; ip_settings >"$ip_unit"
              echo '8.8.8.8 8443' >"$conf/ip-https"; touch "$ip_dir"/{cert,key}.pem
              mkdir -m 0700 "$ip_acme_dir"; touch "$ip_acme_dir/account.pem"
              echo '8.8.8.8' >"$ip_dir/auto-renew"
              echo 'alpn' >"$conf/ip-validation"
              ip_renew_timer >"$ip_renew_unit.timer"; ip_renew_service >"$ip_renew_unit.service";;
  remove) remove_install;;
  purge) purge_install;;
esac
CASE
export PATH="$work/bin:/usr/bin:/bin"
fresh() {
  rm -rf -- "$work/lab"
  rm -f -- deleted group-deleted refuse-user refuse-group refuse-stop wrong-home stopped events foreign race
  mkdir -p lab/{app/cli,conf,data/cli_profiles,bin,backups/upgrade-test,run/inbox,updater}
  echo '星穹算力台 VPS 安装器 1' >lab/conf/managed
  cp lab/conf/managed lab/data-retained
  echo 1 >lab/conf/panel-updates
  echo live >lab/conf/mode
  echo panel.example.test >lab/conf/domain
  touch lab/{app/colab-nexus,app/install.sh,panel.service,update.path,update.service,update.conf,run/enabled,updater/status.json}
  printf '%s\n' 'User=colab-nexus-svc' "ExecStart=$work/lab/app/colab-nexus serve" >lab/panel.service
  ln -s "$work/lab/app/install.sh" lab/bin/colab-fleet
  echo sample >lab/data/cli_profiles/fixture
  echo backup >lab/backups/upgrade-test/fixture
  python3 - <<'PY'
import sqlite3
with sqlite3.connect("lab/data/nexus_v2.db") as db:
    for t in ["racer_tasks","training_jobs","recipe_deployments"]:
        db.execute("CREATE TABLE "+t+"(status TEXT)")
    db.execute("CREATE TABLE pool_nodes(status TEXT,source_type TEXT,mode TEXT,verified_stopped INTEGER)")
PY
}
run() { printf '%s\n' "${2:-DELETE}" | timeout 8 script -qec "bash ./case.sh $1" /dev/null >output; }
verify_kept() { [[ -f lab/data/nexus_v2.db && -f lab/data/cli_profiles/fixture && -f lab/backups/upgrade-test/fixture && -f lab/data-retained ]]; }
verify_gone() {
  local item
  [[ ! -e lab/colab-fleet-ip-renew.timer && ! -e lab/colab-fleet-ip-renew.service ]] || return 1
  for item in data data-retained data-retained-mode data-retained.purging backups app conf panel.service panel.service.d update.path update.service update.conf run updater bin/colab-fleet; do
    [[ ! -e lab/$item && ! -L lab/$item ]] || { echo "未清理 $item"; return 1; }
  done
  [[ -f deleted && -f group-deleted && -f outside/keep ]]
}
mkdir outside
touch outside/keep
fresh
run purge yes
verify_kept
[[ ! -e events ]]
echo '通过：非指定确认词不产生副作用'
fresh
run fixture-ip
echo '# foreign' >>lab/panel.service.d/60-colab-fleet-ip.conf
if run purge; then exit 1; fi
verify_kept
[[ ! -e events ]]
echo '通过：公网入口配置被改动时不执行卸载'
fresh
run fixture-ip
echo '# foreign' >>lab/colab-fleet-ip-renew.timer
if run purge; then exit 1; fi
verify_kept
[[ ! -e events && ! -e stopped ]] || { echo '续期服务被改动时不应先停面板'; exit 1; }
echo '通过：续期服务被改动时不执行卸载'
fresh
run fixture-ip
ln -s "$work/outside" lab/data/link
run purge
verify_gone
grep -qx 'proxy removed' events
echo '通过：完整清理，保留外部链接目标'
fresh
run fixture-ip
run remove
verify_kept
[[ ! -e lab/panel.service.d && ! -e lab/app/ip-https && ! -e lab/conf/ip-https && ! -e lab/conf/ip-acme ]]
[[ ! -e deleted && ! -e lab/panel.service ]]
run purge
verify_gone
echo '通过：普通卸载保留，随后可再次彻底清理'
fresh
mkdir lab/run/inbox/rejected-1234567890123456789
mkdir lab/run/inbox/rejected-1234567890123456790
ln -s "$work/outside" lab/run/inbox/rejected-1234567890123456790/keep
run remove
verify_kept
[[ ! -e lab/run && ! -e lab/updater && -f outside/keep ]] || { echo '拒收目录残留或误清外部文件'; exit 1; }
quarantined=(lab/run.rejected-*/rejected-1234567890123456790/keep)
[[ -L ${quarantined[0]} && $(readlink "${quarantined[0]}") == "$work/outside" ]]
grep -Fxq 'stop colab-fleet-update.service' events
[[ $(grep -n 'disable --now colab-nexus-v2.service' events | cut -d: -f1) -lt $(grep -n 'disable --now colab-fleet-update.path' events | cut -d: -f1) ]]
echo '通过：先停面板，后停更新监视和执行单元，清理拒收目录且不跟随链接'
fresh
mkdir lab/run/inbox/rejected-1234567890123456789
run purge
verify_gone
echo '通过：拒收空目录不妨碍彻底卸载'
fresh
ln -s "$work/outside" lab/run/inbox/rejected-1234567890123456789
if run purge; then exit 1; fi
verify_kept
[[ ! -e events && -f outside/keep ]]
echo '通过：假冒拒收目录的链接在卸载前拦截'
fresh
touch refuse-update-stop
if run remove; then exit 1; fi
rm -f refuse-update-stop
verify_kept
[[ -f lab/update.service && -f lab/updater/status.json && -f lab/conf/panel-updates ]]
echo '通过：更新服务停止失败保留单元和归属记录'
failed=0
for reason in no-marker wrong-home busy train deploy data-link backup-link refuse-stop refuse-user foreign foreign-unit unexpected-file unexpected-inbox unexpected-backup cloud unconfirmed race; do
  fresh
  case "$reason" in
    no-marker) rm lab/data-retained;;
    wrong-home|refuse-stop|refuse-user) touch "$reason";;
    busy|train|deploy)
      python3 - "$reason" <<'PY'
import sqlite3,sys
table,status={"busy":("racer_tasks","running"),"train":("training_jobs","training"),"deploy":("recipe_deployments","starting")}[sys.argv[1]]
with sqlite3.connect("lab/data/nexus_v2.db") as db:
    db.execute("INSERT INTO "+table+" VALUES (?)",(status,))
PY
      ;;
    data-link|backup-link)
      item=data; [[ $reason == data-link ]] || item=backups
      mv "lab/$item" "lab/other"
      ln -s "$work/lab/other" "lab/$item";;
    foreign) run remove; touch foreign;;
    foreign-unit) echo 'User=other' >lab/panel.service;;
    unexpected-file) touch lab/app/unrelated;;
    unexpected-inbox) touch lab/run/inbox/unrelated;;
    unexpected-backup) touch lab/backups/notes;;
    race) touch race;;
    cloud|unconfirmed)
      python3 - "$reason" <<'PY'
import sys,sqlite3
with sqlite3.connect("lab/data/nexus_v2.db") as db:
    db.execute("INSERT INTO pool_nodes VALUES (?,'colab','live',0)",("running" if sys.argv[1]=="cloud" else "stopped",))
PY
      ;;
  esac
  if run purge; then echo "未拦截 $reason"; failed=1; continue; fi
  [[ -e lab/data/nexus_v2.db && -e lab/backups/upgrade-test/fixture && ! -e deleted && -f outside/keep ]]
  case $reason in refuse-*|foreign|race) :;; *) [[ ! -e events ]];; esac
  echo "通过：安全拒绝 $reason"
done
fresh
touch refuse-group
if run purge; then exit 1; fi
verify_kept
rm refuse-group
mv lab/data lab/original
mkdir lab/data
if run purge; then echo '未拦截被替换的数据目录'; exit 1; fi
rmdir lab/data
mv lab/original lab/data
if run purge && verify_gone; then echo '通过：删除组失败可继续'; else echo '失败：删除组失败后无法续清'; failed=1; fi

# 1) 验证 WAL 模式停服无 -shm 时 purge_check_tasks 走临时副本，绝不在数据目录留下 -shm；
#    并拦截 recipe_deployments='reconfiguring'、取消态活跃心跳及手停无心跳待补登记胜卡（review_json 含 "Owned":{）。
fresh
python3 -I - <<'PY'
import sqlite3
with sqlite3.connect("lab/data/nexus_v2.db") as db:
    db.execute("PRAGMA journal_mode=WAL")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN owner_heartbeat_at TEXT")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN finished_at TEXT")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN review_json TEXT")
    db.commit()
PY
rm -f lab/data/nexus_v2.db-wal lab/data/nexus_v2.db-shm
# 空闲 WAL 库核查不得产生 -shm
(
  source ./functions
  data=$work/lab/data
  purge_check_tasks
)
[[ ! -e lab/data/nexus_v2.db-shm ]] || { echo '失败：purge_check_tasks 在原数据目录留下了 -shm'; failed=1; }
for extra_reason in reconfiguring cancel-heartbeat pending-winner; do
  fresh
  python3 -I - "$extra_reason" <<'PY'
import sqlite3, sys
reason = sys.argv[1]
with sqlite3.connect("lab/data/nexus_v2.db") as db:
    db.execute("PRAGMA journal_mode=WAL")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN owner_heartbeat_at TEXT")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN finished_at TEXT")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN review_json TEXT")
    if reason == "reconfiguring":
        db.execute("INSERT INTO recipe_deployments(status) VALUES ('reconfiguring')")
    elif reason == "cancel-heartbeat":
        db.execute("INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,review_json) VALUES ('cancelled','2026-12-15T00:00:00Z',NULL,'{}')")
    elif reason == "pending-winner":
        db.execute("""INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,review_json) VALUES ('cancelled',NULL,NULL,'{"Owned":{"endpoint":"https://x"}}')""")
    db.commit()
PY
  rm -f lab/data/nexus_v2.db-wal lab/data/nexus_v2.db-shm
  if run purge; then echo "未拦截 $extra_reason"; failed=1; continue; fi
  [[ ! -e lab/data/nexus_v2.db-shm ]] || { echo "拦截 $extra_reason 后在数据目录残留 -shm"; failed=1; }
  verify_kept
  echo "通过：安全拒绝 $extra_reason 且未污染 WAL 伴生文件"
done

# 2) 公网证书激活半截中断（已建 ip-acme / ip-validation / 续期单元但未写 auto-renew）时，卸载与彻底卸载须完整清理不阻塞。
fresh
run fixture-ip
rm -f lab/app/ip-https/auto-renew lab/conf/ip-acme/account.pem
run purge
verify_gone
echo '通过：公网证书半截中断残留续期单元与 ip-acme 可被彻底卸载完整清理'
((failed == 0))
