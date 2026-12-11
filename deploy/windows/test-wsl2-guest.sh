#!/usr/bin/env bash
# 在临时目录模拟安装器、systemd 和回环探针，不修改所在系统。
set -euo pipefail
guest=$(realpath "$(dirname "$0")")/install-wsl2-guest.sh
[[ -f $guest ]] || { echo '缺少 WSL 客体安装入口' >&2; exit 1; }
t=$(mktemp -d)
trap 'rm -rf -- "$t"' EXIT
export T=$t
mkdir -p "$t/bin" "$t/systemd"
cat > "$t/download" <<'FIXTURE'
#!/bin/bash
set -eu
echo "$*" >> "$T/actions"
if [[ $1 == --install-cli ]]; then
  grep -Fxq 'NEXUS_WSL_PANEL=18082' "$T/output" || { echo 'CLI 安装前尚未开放面板'; exit 1; }
  echo 'Collecting demo-package>=1.0 (from google-colab-cli)'
  echo 'Downloading https://mirror.invalid/private/file.whl'
  echo '  Downloading https://mirror.invalid/pypi/packages/a9/89/pycparser-3.0-py3-none-any.whl?example=query (62 kB)'
  echo 'Using cached https://mirror.invalid/packages/jedi-0.19.2-py2.py3-none-any.whl (1.6 MB)'
  echo 'Downloading pip-26.0.0-py3-none-any.whl'
  echo 'Installing collected packages: many, packages'
  touch "$T/app/cli/bin/colab"
  chmod +x "$T/app/cli/bin/colab"
  exit
fi
mkdir -p "$T/conf" "$T/app/cli/bin"
echo '星穹算力台 VPS 安装器 1' > "$T/conf/managed"
echo 'yys9253462-gif/colab-fleet' > "$T/conf/repo"
echo 'live' > "$T/conf/mode"
echo 18082 > "$T/conf/port"
cp "$0" "$T/app/install.sh"
touch "$T/app/cli/bin/python"
chmod +x "$T/app/cli/bin/python"
if [[ " $* " == *" --with-cli "* ]]; then
  touch "$T/app/cli/bin/colab"
  chmod +x "$T/app/cli/bin/colab"
fi
FIXTURE
# 伪造 GitHub 公开发行回执，用两组标签和不同的附件内容验证同一启动器。
repo=yys9253462-gif/colab-fleet
api="https://api.github.com/repos/$repo/releases/latest"
release_fixture() {
    python3 - "$t" "${1:-valid}" > "$t/release.json" <<'PY'
import hashlib
import json
from pathlib import Path
import sys

root, case = Path(sys.argv[1]), sys.argv[2]
asset = {"name": "install.sh", "state": "uploaded",
         "digest": "sha256:" + hashlib.sha256((root / "download").read_bytes()).hexdigest()}
release = {"tag_name": (root / "tag").read_text().strip(), "draft": False,
           "prerelease": False, "assets": [asset]}
if case == "missing-asset":
    release["assets"] = []
elif case == "duplicate":
    release["assets"].append(asset.copy())
elif case == "no-digest":
    del asset["digest"]
elif case == "bad-digest":
    asset["digest"] = "sha256:" + "g" * 64
elif case == "incomplete":
    asset["state"] = "starter"
elif case in ("draft", "prerelease"):
    release[case] = True
elif case == "unknown-status":
    del release["prerelease"]
elif case == "unsafe-tag":
    release["tag_name"] = "../latest"
elif case != "valid":
    sys.exit("未知的测试场景")
json.dump(release, sys.stdout)
PY
}
echo v91.2.3 > "$t/tag"
release_fixture
sed -e "s|^export PATH=.*|export PATH=$t/bin:/usr/sbin:/usr/bin:/bin|" \
    -e "s|^app=.*|app=$t/app|" -e "s|^conf=.*|conf=$t/conf|" \
    -e "s|/var/lib/colab-nexus-v2-retained|$t/retained|g" \
    -e "s|/run/systemd/system|$t/systemd|g" -e "s|/proc/1/comm|$t/init|g" "$guest" > "$t/guest"
echo systemd > "$t/init"
cat > "$t/bin/systemctl" <<'MOCK'
#!/bin/bash
case $1 in
    show) echo 1234;;
    is-active) [[ ! -e $T/stopped ]];;
    start) echo start >> "$T/actions";;
esac
MOCK
cat > "$t/bin/curl" <<'MOCK'
#!/bin/bash
set -eu
url='' output=''
while (($#)); do
    case $1 in
        -o|--output) output=$2; shift;;
        http://*|https://*) url=$1;;
    esac
    shift
done
repo=yys9253462-gif/colab-fleet
[[ $url != https://* ]] || echo "$url" >> "$T/requests"
case "$url" in
    "https://api.github.com/repos/$repo/releases/latest")
        [[ ${API_DOWN:-0} != 1 ]] || exit 22
        cp "$T/release.json" "$output";;
    "https://github.com/$repo/releases/download/$(cat "$T/tag")/install.sh")
        cp "$T/download" "$output";;
    http://127.0.0.1:18082/api/ready) echo '{"ready":true}';;
    http://127.0.0.1:18082/api/health) printf '{"mode":"%s","status":"ok","role":"all","version":"2.1.6"}\n' "${MODE:-live}";;
    *) exit 2;;
esac
MOCK
cat > "$t/bin/runuser" <<'MOCK'
#!/bin/bash
case "$*" in
    *' ss '*) printf 'LISTEN 0 4096 127.0.0.1:18082 0.0.0.0:* users:(("colab-nexus",pid=%s,fd=3))\n' "${OWNER:-1234}";;
    *' version') echo '0.8.1';;
    *'keyrings.alt.file'*) exit 0;;
    *) exit 2;;
esac
MOCK
chmod +x "$t/bin/"*
# 始终提供面板基础工具替身，避免测试读取或更改宿主 apt 状态。
ln -s /bin/true "$t/bin/ss"
ln -s /bin/true "$t/bin/sleep"
run() { bash "$t/guest" "$@" > "$t/output" 2>&1; }
check_requests() {
    diff -u <(printf '%s\n' "$@") "$t/requests"
}
check_fresh_install() {
    local tag
    tag=$(cat "$t/tag")
    : > "$t/requests"
    run 18080 || { cat "$t/output" "$t/requests"; return 1; }
    check_requests "$api" "https://github.com/$repo/releases/download/$tag/install.sh"
    grep -Fxq -- "--install --tag $tag --mode live --without-cli --port 18080" "$t/actions"
}
check_fresh_install
grep -Fxq 'NEXUS_WSL_PANEL=18082' "$t/output" || { echo 'CLI 完成前未单独报告面板就绪'; exit 1; }
grep -Fxq 'NEXUS_WSL_PACKAGE=demo-package' "$t/output" && ! grep -q 'mirror.invalid' "$t/output" || { echo '依赖安装信息未正确筛选'; exit 1; }
grep -Fxq 'NEXUS_WSL_FILE=download|pycparser|62 kB' "$t/output" || { echo '实际下载的 wheel 未显示'; exit 1; }
grep -Fxq 'NEXUS_WSL_FILE=cache|jedi|1.6 MB' "$t/output"
grep -Fxq 'NEXUS_WSL_FILE=download|pip|' "$t/output"
grep -Fxq 'NEXUS_WSL_ACTION=cli-unpack' "$t/output"
if grep -Eq 'mirror.invalid|example=query' "$t/output"; then echo '软件源下载地址进入进度'; exit 1; fi
[[ $(tail -n1 "$t/output") == NEXUS_WSL_READY=18082 ]]
: > "$t/requests"
API_DOWN=1 run 18080
[[ $(wc -l < "$t/actions") == 2 ]]
[[ ! -s $t/requests ]] || { echo '复用已有面板时仍在查询发行版本' >&2; exit 1; }
mv "$t/conf" "$t/original-conf"
expect_refusal() {
    : > "$t/requests"
    if run 18080 || [[ -e $t/conf || $(wc -l < "$t/actions") != 2 ]]; then
        echo "错误地接受了场景：$1" >&2; return 1
    fi
    grep -q '^NEXUS_WSL_ERROR=.' "$t/output" || { echo "缺少错误提示：$1" >&2; return 1; }
}
for case in missing-asset duplicate no-digest bad-digest incomplete draft prerelease unknown-status unsafe-tag; do
    release_fixture "$case"
    expect_refusal "$case"
    check_requests "$api"
done
printf 'not json\n' > "$t/release.json"
expect_refusal '无效的发行元数据'
check_requests "$api"
release_fixture
API_DOWN=1 expect_refusal '发行 API 离线'
check_requests "$api"
printf '# 附件被替换\n' >> "$t/download"
expect_refusal '下载件与官方 SHA-256 不一致'
check_requests "$api" "https://github.com/$repo/releases/download/$(cat "$t/tag")/install.sh"
mv "$t/original-conf" "$t/conf"
if MODE=simulation run 18080; then echo '错误地接受了演练模式' >&2; exit 1; fi
if OWNER=9876 run 18080; then echo '错误地接受了其他进程占用的端口' >&2; exit 1; fi
rm "$t/app/cli/bin/colab"
run 18080
[[ $(tail -1 "$t/actions") == --install-cli ]]
run 18080
[[ $(wc -l < "$t/actions") == 3 ]]
touch "$t/stopped"
run 18080
[[ $(tail -1 "$t/actions") == start ]]
echo init > "$t/init"
if WSL_DISTRO_NAME='开发环境' run 18080; then echo '错误地接受了未启用 systemd 的发行版' >&2; exit 1; fi
grep -q '/etc/wsl.conf' "$t/output"
grep -q '开发环境' "$t/output" || { echo 'systemd 提示缺少实际选中的发行版名'; exit 1; }
if run 70000; then echo '错误地接受了越界端口' >&2; exit 1; fi
if run '08888'; then echo '错误地接受了不规范的端口' >&2; exit 1; fi
mv "$t/conf" "$t/reused-conf"
rm "$t/stopped"
echo systemd > "$t/init"
echo v91.2.4 > "$t/tag"
release_fixture
check_fresh_install
echo '通过：动态选择正式版本及摘要、拒绝错误元数据和损坏附件、实际端口、无网络复用、演练模式、监听归属、补装 CLI、重新启动、缺少 systemd、端口校验'
