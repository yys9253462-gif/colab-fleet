#!/usr/bin/env bash
# 参数：候选安装器、旧版和新版的正式 Linux 发行目录、旧标签、新标签。
set -euo pipefail
[[ ${NEXUS_INSTALLER_DISPOSABLE:-} == 1 && -f /run/.containerenv && $EUID == 0 ]] || exit 77
script=$(realpath "$1"); old=$(realpath "$2"); new=$(realpath "$3"); previous=$4; next=$5
case $(uname -m) in x86_64) asset=colab-nexus-v2-linux-amd64;; aarch64) asset=colab-nexus-v2-linux-arm64;; *) exit 77;; esac
fixture=/opt/fleet-update-fixture
mkdir "$fixture" "$fixture/old" "$fixture/new"
for label in old new; do
  cp "${!label}/$asset" "$fixture/$label/$asset"
  cp "$script" "$fixture/$label/install.sh"
  (cd "$fixture/$label"; sha256sum install.sh "$asset" > SHA256SUMS.txt)
done
# 网络仅替换发行端点；systemd 仍通过真实服务用户的请求、真实 PID 和健康探针升级正式二进制。
cat > /usr/local/bin/curl <<'SH'
#!/usr/bin/env bash
set -eu
endpoint='' out='' headers='' format=''
while (($#)); do
  case "$1" in
    https://api.github.com/repos/yys9253462-gif/colab-fleet/releases/latest) endpoint=latest;;
    https://github.com/yys9253462-gif/colab-fleet/releases/latest) endpoint=redirect;;
    https://github.com/yys9253462-gif/colab-fleet/releases/download/*) endpoint=$1;;
    -o) out=$2; shift;;
    -D) headers=$2; shift;;
    -w) format=$2; shift;;
    http://127.0.0.1:*) exec /usr/bin/curl -fsS --max-time 2 "$1";;
  esac; shift
done
[[ -n $out && -n $endpoint ]]
if [[ $endpoint == latest ]]; then
  code=200
  [[ ! -f /opt/fleet-update-fixture/ratelimited ]] || code=429
  [[ -z $headers ]] || printf 'HTTP/1.1 %s Fixture\r\n\r\n' "$code" > "$headers"
  cp /opt/fleet-update-fixture/release.json "$out"
  printf '%s' "${format//'%{http_code}'/$code}"
  exit
fi
if [[ $endpoint == redirect ]]; then
  tag=$(cat /opt/fleet-update-fixture/ratelimited)
  format=${format//'%{http_code}'/302}
  printf '%s' "${format//'%{redirect_url}'/https://github.com/yys9253462-gif/colab-fleet/releases/tag/$tag}"
  exit
fi
cp "/opt/fleet-update-fixture/new/${endpoint##*/}" "$out"
SH
chmod 0755 /usr/local/bin/curl
printf '{"tag_name":"%s","prerelease":false,"draft":false}\n' "$next" > "$fixture/release.json"
bash "$script" --install --tag "$previous" --assets-dir "$fixture/old"
state=/var/lib/colab-fleet-updater/status.json
inbox=/run/colab-fleet-update/inbox
test -f /run/colab-fleet-update/enabled
systemctl is-active --quiet colab-fleet-update.path
user=colab-nexus-svc
submit() {
  runuser -u "$user" -- sh -ec 'f=$(mktemp "$1/.request-XXXXXX"); printf "%s\n" "$2" > "$f"; ln "$f" "$1/request"; rm "$f"' sh "$inbox" "$1"
}
expect() {
  for ((i=0; i<600; i++)); do
    if [[ ! -e $inbox/request && ! -L $inbox/request && -f $state ]] && python3 -c 'import json,sys;s=json.load(open(sys.argv[1]));sys.exit(not(s["status"]==sys.argv[2] and sys.argv[3] in s["message"]))' "$state" "$1" "$2"; then return; fi
    if systemctl is-failed --quiet colab-fleet-update.path; then
      echo "更新监听在连续请求后失效" >&2
      systemctl show colab-fleet-update.path colab-fleet-update.service -p Result -p StartLimitBurst -p StartLimitIntervalUSec >&2
      return 1
    fi
    sleep .1
  done
  journalctl -u colab-fleet-update.service -n 30 --no-pager
  return 1
}
runuser -u "$user" -- test ! -w /var/lib/colab-fleet-updater
submit v1.0.0; expect failed '更新'
test "$(cat /etc/colab-nexus-v2/tag)" = "$previous"
runuser -u "$user" -- ln -s /etc/hostname "$inbox/request"; expect failed '无效'
pid=$(systemctl show colab-nexus-v2 -p MainPID --value)
runuser -u "$user" -- python3 - <<'PY'
import sqlite3
with sqlite3.connect("/var/lib/colab-nexus-v2/nexus_v2.db") as db:
    db.execute("INSERT INTO training_jobs(id,name,node_id,status,created_at,updated_at) VALUES ('panel-update-test','simulation','test','training','','')")
PY
submit "$next"; expect failed '训练任务'
[[ $pid == "$(systemctl show colab-nexus-v2 -p MainPID --value)" ]]
runuser -u "$user" -- python3 - <<'PY'
import sqlite3
with sqlite3.connect("/var/lib/colab-nexus-v2/nexus_v2.db") as db:
    db.execute("UPDATE training_jobs SET status='completed' WHERE id='panel-update-test'")
    db.execute("INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,status,created_at) VALUES ('panel-update-deploy-test','recipe-test','test-model','node-test','deploying','')")
PY
submit "$next"; expect failed '存在进行中的模型部署或停止任务'
[[ $pid == "$(systemctl show colab-nexus-v2 -p MainPID --value)" ]]
runuser -u "$user" -- python3 - <<'PY'
import sqlite3
with sqlite3.connect("/var/lib/colab-nexus-v2/nexus_v2.db") as db:
    db.execute("UPDATE recipe_deployments SET status='stopped' WHERE id='panel-update-deploy-test'")
PY
printf '{"tag_name":"%s","prerelease":true,"draft":false}\n' "$next" > "$fixture/release.json"
submit "$next"; expect failed '正式版已变化'
printf '{"tag_name":"%s","prerelease":false,"draft":false}\n' "$next" > "$fixture/release.json"
printf '%s\n' "$next" > "$fixture/ratelimited"
# 第六次连续触发必须实际执行，前五次受保护的拒绝不能令后续合法升级永久失效。
submit "$next"; expect succeeded "$next"
systemctl is-active --quiet colab-fleet-update.path
test "$(cat /etc/colab-nexus-v2/tag)" = "$next"
systemctl is-active --quiet colab-nexus-v2
port=$(cat /etc/colab-nexus-v2/port)
/usr/bin/curl -fsS "http://127.0.0.1:$port/api/health" | python3 -c 'import json,sys;assert json.load(sys.stdin)["version"]==sys.argv[1]' "$next"
find /var/backups/colab-nexus-v2 -name nexus_v2.db | grep -q .
test ! -w "$state" || runuser -u "$user" -- test ! -w "$state"
bash "$script" --remove
test ! -e /etc/systemd/system/colab-fleet-update.path && test ! -e /run/colab-fleet-update/enabled
test -f /var/lib/colab-nexus-v2/nexus_v2.db
# 老版自身完成终端升级时不会运行目标脚本，验证新版激活命令能补装单位。
if ! grep -Fq -- '--process-panel-update' "$old/install.sh"; then
  bash "$old/install.sh" --install --tag "$previous" --assets-dir "$old" --mode simulation
  colab-fleet --upgrade --tag "$next" --assets-dir "$fixture/new"
  test ! -f /run/colab-fleet-update/enabled
  colab-fleet --enable-panel-updates
  systemctl is-active --quiet colab-fleet-update.path
  colab-fleet --remove
fi
echo '真实 systemd 路径触发、任务保护、版本校验、正式二进制升级、健康检查、备份、旧版激活与卸载均通过。'
