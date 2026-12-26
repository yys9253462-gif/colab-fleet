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
[[ $(grep -n 'disable --now colab-nexus-v2.service' events | cut -d: -f1) -lt $(grep -n 'proxy removed' events | cut -d: -f1) ]] || { echo 'S62 失败：停服必须先于移除域名反代' >&2; exit 1; }
echo '通过：先停面板，后停更新监视和执行单元，再移除域名反代，清理拒收目录且不跟随链接'
fresh
rmdir lab/app/cli
ln -s "$work/outside" lab/app/cli
if run remove; then echo 'S62 失败：remove_install 未拦截 $app/cli 符号链接' >&2; exit 1; fi
[[ -f outside/keep ]] || { echo 'S62 失败：remove_install 跟随 $app/cli 符号链接删了外部目标' >&2; exit 1; }
echo '通过 S62：普通卸载拦截 $app/cli 符号链接且不伤外部文件'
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

# 3) S54 S53-P2-68：工作目录含 .env 或历史回滚程序 colab-nexus.bak-* 时，卸载保留数据后选 1 恢复与选 7 彻底卸载均不得死锁，且符号链接/陌生文件仍须拦截。
fresh
printf 'COLAB_NEXUS_EXTRA=1\n' >lab/app/.env
printf 'old-bak-binary\n' >lab/app/colab-nexus.bak-20261217
run remove
verify_kept
[[ -f lab/app/.env && -f lab/app/colab-nexus.bak-20261217 && ! -e lab/app/colab-nexus ]] ||
  { echo 'S54 S53-P2-68 失败：普通卸载保留数据时未保留 .env 或历史回滚程序' >&2; failed=1; }

# 3a) 卸载保留态（retained=1）下模拟选 1 恢复安装（fresh_install）不得因保留 .env / bak 的 $app 目录死锁。
(
  set -euo pipefail
  restore_dir="$work/s54-restore"
  mkdir -p "$restore_dir/tmp" "$restore_dir/bin"
  cp -a "$work/lab" "$restore_dir/lab"
  source <(sed -n '/^fresh_install() {$/,/^}$/p; /^purge_[a-z_]*() {$/,/^}$/p; /^managed() /p; /^saved() /p; /^save() /p; /^say() /p; /^die() /p' "$src")
  app="$restore_dir/lab/app"
  data="$restore_dir/lab/data"
  conf="$restore_dir/lab/conf"
  unit="$restore_dir/lab/panel.service"
  menu_cmd="$restore_dir/lab/bin/colab-fleet"
  retained_marker="$restore_dir/lab/data-retained"
  retained_mode="$restore_dir/lab/data-retained-mode"
  purge_state="$retained_marker.purging"
  tmp="$restore_dir/tmp"
  service=colab-nexus-v2.service
  user=$(id -un)
  marker='星穹算力台 VPS 安装器 1'
  mode=live repo=yys9253462-gif/colab-fleet tag=v2.2.54 port=18765 interactive=0 retained=1
  printf 'new-bin\n' >"$tmp/binary"
  printf '#!/usr/bin/env bash\n' >"$tmp/install.sh"
  mkdir -p /tmp
  base_tools() { :; }
  select_port() { :; }
  fetch_binary() { :; }
  write_unit() { printf 'unit\n' >"$unit"; }
  wait_health() { return 0; }
  access_hint() { :; }
  systemctl() {
    if [[ $1 == show && $* == *LoadState* ]]; then echo not-found; return 0; fi
    return 0
  }
  stat() {
    if [[ $1 == -c && $2 == %u ]]; then echo 0
    elif [[ $1 == -c && $2 == %U ]]; then echo "$user"
    else command stat "$@"; fi
  }
  id() {
    if [[ $1 == -gn ]]; then echo "$user"; else return 0; fi
  }
  install() {
    if [[ $* == *"/usr/local/bin"* ]]; then return 0; fi
    if [[ $1 == -d && $2 == -m && $3 == 0700 && $4 == -o ]]; then mkdir -p "${@: -1}"; return 0; fi
    command install "$@"
  }
  fresh_install >"$restore_dir/ok.log" 2>&1
  [[ $(cat "$app/.env") == 'COLAB_NEXUS_EXTRA=1' && $(cat "$app/colab-nexus.bak-20261217") == 'old-bak-binary' && -x $app/colab-nexus ]]
  # 反例：retained=0 或 $app 混入陌生文件 / 符号链接 .env 时必须拒绝接管。
  rm -rf "$restore_dir/lab2"
  cp -a "$work/lab" "$restore_dir/lab2"
  app="$restore_dir/lab2/app" data="$restore_dir/lab2/data" conf="$restore_dir/lab2/conf"
  unit="$restore_dir/lab2/panel.service" menu_cmd="$restore_dir/lab2/bin/colab-fleet"
  retained_marker="$restore_dir/lab2/data-retained" purge_state="$retained_marker.purging"
  if (retained=0; fresh_install) >"$restore_dir/bad0.log" 2>&1; then exit 1; fi
  touch "$app/unrelated"
  if (retained=1; fresh_install) >"$restore_dir/bad1.log" 2>&1; then exit 1; fi
  rm -f "$app/unrelated" "$app/.env"
  ln -s "$work/outside/keep" "$app/.env"
  if (retained=1; fresh_install) >"$restore_dir/bad2.log" 2>&1; then exit 1; fi
) || { echo 'S54 S53-P2-68 失败：卸载保留态选 1 恢复安装（fresh_install）被死锁或未拦截非法残留' >&2; failed=1; }

# 3b) 卸载保留态下直接选 7 彻底卸载必须解除死锁并清理干净。
if ! run purge || ! verify_gone; then
  echo 'S54 S53-P2-68 失败：存在 .env 与 colab-nexus.bak-* 卸载保留后无法选 7 彻底卸载' >&2
  cat output >&2 || true
  failed=1
fi

# 3c) 已安装态下存在 .env 与 colab-nexus.bak-* 直接选 7 彻底卸载也须一次性清理干净。
fresh
printf 'COLAB_NEXUS_EXTRA=1\n' >lab/app/.env
printf 'old-bak-binary\n' >lab/app/colab-nexus.bak-20261217
if ! run purge || ! verify_gone; then
  echo 'S54 S53-P2-68 失败：已安装态存在 .env 与 colab-nexus.bak-* 无法直接彻底卸载' >&2
  cat output >&2 || true
  failed=1
fi

# 3d) 符号链接 .env 与符号链接 colab-nexus.bak-* 仍必须被彻底卸载拦截，严禁误删外部目标。
for sym_name in .env colab-nexus.bak-20261217; do
  fresh
  ln -s "$work/outside/keep" "lab/app/$sym_name"
  if run purge; then
    echo "S54 S53-P2-68 失败：彻底卸载未拦截符号链接 $sym_name" >&2
    failed=1
  fi
  verify_kept
  [[ -f outside/keep ]] || { echo "S54 S53-P2-68 失败：误删外部链接目标 $sym_name" >&2; failed=1; }
done
echo '通过：S54 S53-P2-68 存在 .env 与历史回滚程序时卸载保留后可恢复也可彻底卸载，并拦截链接伪造'

# 4) S54 S53-P2-69：彻底卸载门禁 purge_check_tasks 同步拦截 succeeded 延迟补查收尾态及非取消态待补登记胜卡（"Owned":{），写终态后放行。
for s69_case in succeeded-delayed-recheck failed-pending-winner succeeded-pending-winner; do
  fresh
  python3 -I - "$s69_case" <<'PY'
import sqlite3, sys
case = sys.argv[1]
with sqlite3.connect("lab/data/nexus_v2.db") as db:
    db.execute("PRAGMA journal_mode=WAL")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN owner_heartbeat_at TEXT")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN finished_at TEXT")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN review_json TEXT")
    if case == "succeeded-delayed-recheck":
        db.execute("INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,review_json) VALUES ('succeeded','2026-12-15T00:00:00Z',NULL,'{}')")
    elif case == "failed-pending-winner":
        db.execute("""INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,review_json) VALUES ('failed',NULL,NULL,'{"Owned":{"endpoint":"https://x"}}')""")
    elif case == "succeeded-pending-winner":
        db.execute("""INSERT INTO racer_tasks(status,owner_heartbeat_at,finished_at,review_json) VALUES ('succeeded',NULL,NULL,'{"Owned":{"endpoint":"https://x"}}')""")
    db.commit()
PY
  rm -f lab/data/nexus_v2.db-wal lab/data/nexus_v2.db-shm
  if (source ./functions; data=$work/lab/data; purge_check_tasks) >/dev/null 2>&1; then
    echo "S54 S53-P2-69 失败：purge_check_tasks 漏过 $s69_case" >&2
    failed=1
    continue
  fi
  [[ ! -e lab/data/nexus_v2.db-shm ]] || { echo "S54 S53-P2-69 失败：拦截 $s69_case 后残留 -shm" >&2; failed=1; }
  if run purge; then
    echo "S54 S53-P2-69 失败：完整彻底卸载流程漏过 $s69_case" >&2
    failed=1
    continue
  fi
  verify_kept
  # 写入终态 finished_at 后应当放行。
  python3 -I - <<'PY'
import sqlite3
with sqlite3.connect("lab/data/nexus_v2.db") as db:
    db.execute("UPDATE racer_tasks SET finished_at='2026-12-15T00:02:00Z'")
    db.commit()
PY
  rm -f lab/data/nexus_v2.db-wal lab/data/nexus_v2.db-shm
  if ! (source ./functions; data=$work/lab/data; purge_check_tasks) >/dev/null 2>&1; then
    echo "S54 S53-P2-69 失败：$s69_case 写入终态后仍被误拦截" >&2
    failed=1
  fi
done
echo '通过：S54 S53-P2-69 彻底卸载门禁拦截 succeeded 延迟补查与非取消态待补登记胜卡，写终态后放行'

# 5) S55-P1-41（X2-01 / M27-02）：彻底卸载门禁 purge_check_tasks 跨全模式用 json.loads 拦截无心跳未闭合 Claims、非空 ManualEndpoint 及畸形 review_json，全闭合与写终态放行。
for s55_case in cancelled-open-claim succeeded-open-claim cancelled-manual-ep succeeded-manual-ep sim-open-claim malformed-review; do
  fresh
  python3 -I - "$s55_case" <<'PY'
import sqlite3, sys
case = sys.argv[1]
with sqlite3.connect("lab/data/nexus_v2.db") as db:
    db.execute("PRAGMA journal_mode=WAL")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN mode TEXT DEFAULT 'live'")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN owner_heartbeat_at TEXT")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN finished_at TEXT")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN review_json TEXT")
    cases = {
        "cancelled-open-claim": ("cancelled", "live", '{"Accounts":{"acc-1":{"Claims":[{"Kind":"cli","Name":"s-1","Resolved":false}]}}}'),
        "succeeded-open-claim": ("succeeded", "live", '{"Accounts":{"acc-1":{"Claims":[{"Kind":"cli","Name":"s-2"}]}}}'),
        "cancelled-manual-ep": ("cancelled", "live", '{"Accounts":{"acc-1":{"ManualEndpoint":"m-s-manual-1"}}}'),
        "succeeded-manual-ep": ("succeeded", "live", '{"Accounts":{"acc-1":{"ManualEndpoint":"m-s-manual-2"}}}'),
        "sim-open-claim": ("cancelled", "simulation", '{"Accounts":{"acc-2":{"Claims":[{"Kind":"legacy","NotebookHash":"abc"}]}}}'),
        "malformed-review": ("cancelled", "live", '{broken-json'),
    }
    st, md, raw = cases[case]
    db.execute(
        "INSERT INTO racer_tasks(status,mode,owner_heartbeat_at,finished_at,review_json) VALUES (?,?,NULL,NULL,?)",
        (st, md, raw),
    )
    db.commit()
PY
  rm -f lab/data/nexus_v2.db-wal lab/data/nexus_v2.db-shm
  if (source ./functions; data=$work/lab/data; purge_check_tasks) >/dev/null 2>&1; then
    echo "S55 X2-01/M27-02 失败：purge_check_tasks 漏过无心跳留置场景 $s55_case" >&2
    failed=1
    continue
  fi
  [[ ! -e lab/data/nexus_v2.db-shm ]] || { echo "S55 X2-01/M27-02 失败：拦截 $s55_case 后残留 -shm" >&2; failed=1; }
  if run purge; then
    echo "S55 X2-01/M27-02 失败：完整彻底卸载流程漏过 $s55_case" >&2
    failed=1
    continue
  fi
  verify_kept
  # 写入终态 finished_at 后应当放行。
  python3 -I - <<'PY'
import sqlite3
with sqlite3.connect("lab/data/nexus_v2.db") as db:
    db.execute("UPDATE racer_tasks SET finished_at='2026-12-17T00:05:00Z'")
    db.commit()
PY
  rm -f lab/data/nexus_v2.db-wal lab/data/nexus_v2.db-shm
  if ! (source ./functions; data=$work/lab/data; purge_check_tasks) >/dev/null 2>&1; then
    echo "S55 X2-01/M27-02 失败：$s55_case 写入终态后仍被误拦截" >&2
    failed=1
  fi
done
# 正例防假阳性：Claims 全部 Resolved=true 且无 ManualEndpoint / Owned 时放行彻底卸载检查。
fresh
python3 -I - <<'PY'
import sqlite3
with sqlite3.connect("lab/data/nexus_v2.db") as db:
    db.execute("PRAGMA journal_mode=WAL")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN mode TEXT DEFAULT 'live'")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN owner_heartbeat_at TEXT")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN finished_at TEXT")
    db.execute("ALTER TABLE racer_tasks ADD COLUMN review_json TEXT")
    db.execute(
        """INSERT INTO racer_tasks(status,mode,owner_heartbeat_at,finished_at,review_json)
           VALUES ('cancelled','live',NULL,NULL,'{"Accounts":{"acc-1":{"Claims":[{"Kind":"cli","Name":"s-done","Resolved":true}]}}}')"""
    )
    db.commit()
PY
rm -f lab/data/nexus_v2.db-wal lab/data/nexus_v2.db-shm
if ! (source ./functions; data=$work/lab/data; purge_check_tasks) >/dev/null 2>&1; then
  echo 'S55 X2-01/M27-02 失败：全部已闭合 Claims 触发了 purge_check_tasks 假阳性拦截' >&2
  failed=1
fi
echo '通过：S55 X2-01/M27-02 彻底卸载门禁跨全模式精确解析 review_json，拦截无心跳未闭合留置且无全闭合假阳性'

# S65（S64-A33-03）：ip-acme 目录存在持久化互斥锁 .ipcert.lock 时，remove 与 purge 均必须完整清理且不触发来源不明拦截。
fresh
run fixture-ip
: >lab/conf/ip-acme/.ipcert.lock
chmod 0600 lab/conf/ip-acme/.ipcert.lock
run remove
[[ ! -e lab/conf/ip-acme && ! -e lab/conf ]] ||
  { echo 'S65 S64-A33-03 失败：存在 .ipcert.lock 时普通卸载残留 ip-acme 或 conf 目录' >&2; failed=1; }
fresh
run fixture-ip
: >lab/conf/ip-acme/.ipcert.lock
chmod 0600 lab/conf/ip-acme/.ipcert.lock
run purge
verify_gone
echo '通过：S65 S64-A33-03 存在 .ipcert.lock 时普通卸载与彻底卸载均零残留放行'

# S84 BUG-06（1）：残留升级快照 .upgrade-final-snapshot(.new) 常规文件允许彻底卸载，符号链接仍必须拦截。
fresh
printf 'snap\n' >lab/app/.upgrade-final-snapshot
printf 'snap-new\n' >lab/app/.upgrade-final-snapshot.new
run purge
verify_gone
fresh
ln -s /etc/hostname lab/app/.upgrade-final-snapshot
if run purge; then
  echo 'S84 BUG-06 失败：符号链接形态的 .upgrade-final-snapshot 未被 purge_layout 拦截' >&2
  failed=1
fi
verify_kept

# S84 BUG-06（2）：update_result 写入 status.json 异常时必须回收临时文件，不在 $update_state 留下 tmp* 残留。
bad_updater=$(mktemp -d "$work/updater-fail.XXXXXX")
mkdir -p "$bad_updater/status.json"
if (
  update_state="$bad_updater"
  source <(sed -n '/^update_result() {$/,/^}$/p' "$src")
  update_result failed v2.2.81 '测试写入失败回收'
) >/dev/null 2>&1; then
  echo 'S84 BUG-06 失败：status.json 为目录时 update_result 竟未报错' >&2
  failed=1
fi
leftover_tmps=$(find "$bad_updater" -maxdepth 1 -type f | wc -l)
if [[ $leftover_tmps != 0 ]]; then
  echo "S84 BUG-06 失败：update_result 失败后残留 ${leftover_tmps} 个临时文件" >&2
  failed=1
fi
rm -rf -- "$bad_updater"
echo '通过：S84 BUG-06 彻底卸载放行常规升级快照并拦截软链，且 update_result 异常路径零临时文件残留'
((failed == 0))
