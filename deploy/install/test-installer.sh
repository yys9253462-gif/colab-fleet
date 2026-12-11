#!/usr/bin/env bash
# 在一次性 systemd 测试机中以 root 运行。参数分别为安装脚本、发行包目录及版本。
set -euo pipefail
[[ ${NEXUS_INSTALLER_DISPOSABLE:-} == 1 && -f /run/.containerenv && $EUID == 0 ]] || {
  echo '本测试仅在显式指定的一次性 Podman 容器中运行。' >&2; exit 1;
}
script=$(realpath "$1"); assets=$(realpath "$2"); version=$3
app=/opt/colab-nexus-v2
state=/etc/colab-nexus-v2
port=18767
unit=colab-nexus-v2
site=/etc/caddy/colab-nexus-v2.caddy
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
run() { bash "$script" "$@"; }
refuse() { if run "$@" </dev/null > "$tmp/refusal" 2>&1; then echo "应当拒绝：$1" >&2; exit 1; fi; }
local_url="http://127.0.0.1:$port"
install_args=(--install --port "$port" --tag "$version" --assets-dir "$assets")

mkdir -p "$app"
refuse "${install_args[@]}"; rmdir "$app"
cp -a "$assets" "$tmp/bad"; sed -i 's/^./fX/' "$tmp/bad/SHA256SUMS.txt"
refuse --install --assets-dir "$tmp/bad" --tag "$version"
[[ ! -e $app && ! -e $state ]]
run "${install_args[@]}"
curl -fsS "$local_url/api/health" | python3 -c 'import json,sys; assert json.load(sys.stdin)["mode"] == "live"'
systemctl is-enabled --quiet "$unit"
colab-fleet --status
printf '3\n' | script -qec colab-fleet /dev/null > "$tmp/menu"
grep -q '本地服务就绪' "$tmp/menu"
[[ $(ss -lntH "sport = :$port" | awk '{print $4}') == 127.0.0.1:$port ]]
pid=$(systemctl show "$unit" -p MainPID --value)
run "${install_args[@]}"; run --status
run --upgrade --tag "$version" --assets-dir "$assets"
[[ $(systemctl show "$unit" -p MainPID --value) == "$pid" ]]

refuse --bind-domain panel.example.test
[[ ! -e $site ]]
refuse --bind-domain 'a/b' --dry-run
# 使用私有测试 CA 签发隔离域名，避免申请公众证书。已有站点必须始终可用。
cp /etc/caddy/Caddyfile "$tmp/Caddyfile.original"
cat > /etc/caddy/Caddyfile <<'CADDY'
{
    local_certs
}
http://previous.example.test {
    respond "original"
}
CADDY
systemctl restart caddy
curl --retry 4 --retry-connrefused -fsS -H 'Host: previous.example.test' http://127.0.0.1 | grep -x original
# 模拟管理员在安装终端输入两遍随机初始口令；不读取、记录或展示设置接口的令牌。
python3 - "$script" <<'PY'
import os,pty,secrets,select,sys,time
password=secrets.token_urlsafe(28).encode()
pid,fd=pty.fork()
if not pid:
    os.execvp("bash",["bash",sys.argv[1],"--bind-domain","panel.example.test"])
output=b""
deadline=time.monotonic()+90
for prompt in ("初始管理员口令（12 至 128 位）：","再次输入："):
    while prompt.encode() not in output:
        if time.monotonic()>deadline:
            sys.exit("等待口令提示超时")
        if select.select([fd],[],[],1)[0]:
            output+=os.read(fd,4096)
    os.write(fd,password+b"\n")
while True:
    if time.monotonic()>deadline:
        os.kill(pid,15); sys.exit("等待绑定域名超时")
    if select.select([fd],[],[],1)[0]:
        try:
            output+=os.read(fd,4096)
        except OSError:
            break
_,status=os.waitpid(pid,0)
if status!=0 or password in output:
    sys.exit("首次交互设置口令及绑定域名未通过")
PY
[[ $(cat "$state/domain") == panel.example.test ]]
ca=/var/lib/caddy/.local/share/caddy/pki/authorities/local/root.crt
curl --cacert "$ca" --retry-all-errors --retry 3 -fsS --resolve panel.example.test:443:127.0.0.1 https://panel.example.test/api/ready |
  python3 -c 'import json,sys;assert json.load(sys.stdin)["ready"] is True'
run --bind-domain panel.example.test
refuse --bind-domain previous.example.test
[[ $(grep -Fc "import $site" /etc/caddy/Caddyfile) == 1 ]]
curl -fsS -H 'Host: previous.example.test' http://127.0.0.1 | grep -x original

# 新的发行包通过 SHA 校验，但版本与健康探针不一致，应自动恢复旧程序和已保存的版本。
mkdir "$tmp/failed-upgrade"
file=$(basename "$(find "$assets" -maxdepth 1 -name 'colab-nexus-v2-linux-*' -type f | head -1)")
cp "$assets/$file" "$tmp/failed-upgrade/$file"
cp "$assets/install.sh" "$tmp/failed-upgrade/install.sh"
printf '\0' >> "$tmp/failed-upgrade/$file"
(cd "$tmp/failed-upgrade"; sha256sum "$file" install.sh > SHA256SUMS.txt)
refuse --upgrade --tag v999.0.0 --assets-dir "$tmp/failed-upgrade"
cmp "$assets/$file" "$app/colab-nexus"
run --status
python3 - <<'PY'
import sqlite3,glob
backups=glob.glob("/var/backups/colab-nexus-v2/upgrade-*/nexus_v2.db")
assert backups
db=sqlite3.connect("file:"+backups[-1]+"?mode=ro",uri=True)
assert db.execute("pragma integrity_check").fetchone()==("ok",)
PY
run --remove
[[ ! -e $site && ! -e $app && ! -L /usr/local/bin/colab-fleet && -f /var/lib/colab-nexus-v2/nexus_v2.db ]]
curl -fsS -H 'Host: previous.example.test' http://127.0.0.1 | grep -x original
run "${install_args[@]}"
curl -fsS "$local_url/api/auth/status" | python3 -c 'import json,sys; assert json.load(sys.stdin)["initialized"] is True'
echo 'VPS 安装、幂等、管理员初始化、真实本地 TLS、共享反代、升级恢复、卸载重装通过。'
