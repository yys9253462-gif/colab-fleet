#!/usr/bin/env bash
# 在临时目录模拟安装器、systemd 和回环探针，不修改所在系统。
set -euo pipefail
guest=$(realpath "$(dirname "$0")")/install-wsl2-guest.sh
[[ -f $guest ]] || { echo '缺少 WSL 客体安装入口' >&2; exit 1; }
t=$(mktemp -d)
trap 'rm -rf -- "$t"' EXIT
export T=$t
# 缩短真实进度过滤器的读超时，模拟长时间无输出与 uv 的不同阶段。
(
  source <(sed -n '/^installer_progress() {$/,/^}$/p' "$guest" | sed 's/read -r -t 45/read -r -t 0.05/')
  {
    echo 'Downloading cpython-3.12-linux-x86_64-gnu (download)'
    /usr/bin/sleep 0.18
    echo 'Resolved 22 packages in 1.1s'
    echo 'Prepared 22 packages in 3.2s'
    echo 'Installed 22 packages in 0.1s'
  } | installer_progress >"$t/progress"
  for tag in HEARTBEAT ACTION=uv-python ACTION=uv-resolve ACTION=uv-prepare ACTION=cli-unpack; do
    grep -Fxq "NEXUS_WSL_$tag" "$t/progress" || { echo "缺少进度 $tag"; exit 1; }
  done
  echo '通过 WSL 静默心跳与 uv 进度'
)
unset NEXUS_WSL_CLI_TIMEOUT
mkdir -p "$t/bin" "$t/systemd"
echo fixture > "$t/ca.crt"
printf '#!/bin/bash\nexec %q "$@"\n' "$(command -v python3)" > "$t/bin/python3"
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
  printf '#!/bin/sh\nexit 0\n' > "$T/app/cli/bin/colab"
  chmod +x "$T/app/cli/bin/colab"
  exit
fi
mkdir -p "$T/conf" "$T/app/cli/bin"
echo '星穹算力台 VPS 安装器 1' > "$T/conf/managed"
echo 'yys9253462-gif/colab-fleet' > "$T/conf/repo"
echo 'live' > "$T/conf/mode"
echo 18082 > "$T/conf/port"
cp "$0" "$T/app/install.sh"
printf '#!/bin/sh\nexit 0\n' > "$T/app/cli/bin/python"
chmod +x "$T/app/cli/bin/python"
if [[ " $* " == *" --with-cli "* ]]; then
  printf '#!/bin/sh\nexit 0\n' > "$T/app/cli/bin/colab"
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
    -e "s|^app=.*|app=$t/app|" -e "s|^conf=.*|conf=$t/conf|" -e "s|^data=.*|data=$t/data|" \
    -e "s|/var/lib/colab-nexus-v2-retained|$t/retained|g" \
    -e "s|/etc/ssl/certs/ca-certificates.crt|$t/ca.crt|g" \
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
url='' output='' headers='' format='' fail=0 follow=0
while (($#)); do
    case $1 in
        -o|--output) output=$2; shift;;
        -D|--dump-header) headers=$2; shift;;
        -w|--write-out) format=$2; shift;;
        -f|--fail) fail=1;;
        -L|--location) follow=1;;
        -fsSL) fail=1; follow=1;;
        http://*|https://*) url=$1;;
    esac
    shift
done
repo=yys9253462-gif/colab-fleet
status=200
redirect=''
[[ $url != https://* ]] || echo "$url" >> "$T/requests"
case "$url" in
    "https://api.github.com/repos/$repo/releases/latest")
        if [[ -f $T/no-dns-once ]]; then rm "$T/no-dns-once"; exit 6; fi
        [[ ${API_DOWN:-0} != 1 ]] || exit 22
        status=${API_STATUS:-200}
        if [[ $status == 200 ]]; then cp "$T/release.json" "$output"
        else printf '{"message":"%s"}' "${API_MESSAGE:-Forbidden}" > "$output"; fi
        if [[ -n $headers ]]; then
            # 前置代理握手不属于 API 回执，不能借用上一块响应头作为限流依据。
            printf 'HTTP/1.1 200 Connection established\r\nx-ratelimit-remaining: 0\r\n\r\nHTTP/2 %s\r\n' "$status" > "$headers"
            [[ -z ${API_REMAINING:-} ]] || printf 'X-RateLimit-Remaining: %s\r\n' "$API_REMAINING" >> "$headers"
            [[ -z ${API_RETRY:-} ]] || printf 'Retry-After: %s\r\n' "$API_RETRY" >> "$headers"
            printf '\r\n' >> "$headers"
        fi;;
    "https://github.com/$repo/releases/latest")
        [[ $follow == 0 ]] || { echo '不应跟随 latest 的下一跳' >&2; exit 2; }
        status=${PAGE_STATUS:-302}
        redirect=${PAGE_LOCATION:-https://github.com/$repo/releases/tag/$(cat "$T/tag")}
        ;;
    "https://github.com/$repo/releases/download/$(cat "$T/tag")/SHA256SUMS.txt")
        [[ ${SUMS_DOWN:-0} != 1 ]] || exit 22
        cp "$T/sums" "$output";;
    "https://github.com/$repo/releases/download/$(cat "$T/tag")/install.sh")
        [[ ${INSTALL_DOWN:-0} != 1 ]] || exit 22
        cp "$T/download" "$output";;
    http://127.0.0.1:18082/api/ready) echo '{"ready":true}';;
    http://127.0.0.1:18082/api/health) printf '{"mode":"%s","status":"ok","role":"all","version":"2.1.6"}\n' "${MODE:-live}";;
    *) exit 2;;
esac
case $format in
    '%{http_code}') printf '%s' "$status";;
    '%{http_code} %{redirect_url}') printf '%s %s' "$status" "$redirect";;
    '') ;;
    *) exit 2;;
esac
if ((fail && status >= 400)); then exit 22; fi
MOCK
cat > "$t/bin/runuser" <<'MOCK'
#!/bin/bash
case "$*" in
    *' ss '*) printf 'LISTEN 0 4096 127.0.0.1:18082 0.0.0.0:* users:(("colab-nexus",pid=%s,fd=3))\n' "${OWNER:-1234}";;
    *' version')
        [[ ! -f $T/slow-cli ]] || /usr/bin/sleep 2
        echo '0.8.1';;
    *'keyrings.alt.file'*) exit 0;;
    *) exit 2;;
esac
MOCK
cat > "$t/bin/timeout" <<'MOCK'
#!/bin/bash
set -eu
if [[ $# == 6 && $1 == -k && $2 == 15 && $3 == "${NEXUS_WSL_CLI_TIMEOUT:-600}" &&
      $4 == bash && $5 == "$T/app/install.sh" && $6 == --install-cli ]]; then
  # 安装走独立限时，不能套用版本探针的参数或放行其他命令。
  echo "$3" >> "$T/install-timeouts"
  [[ ! -f $T/install-timeout ]] || exit 124
  exec /usr/bin/timeout "$@"
elif [[ $1 == -k && $2 == 5 && $3 == 30 && $4 == runuser ]]; then
  shift 3
  if [[ -f $T/slow-cli && $* == *' version' ]]; then exec /usr/bin/timeout -k 1 0.5 "$@"; fi
else
  exit 2
fi
exec "$@"
MOCK
cat > "$t/bin/apt-get" <<'MOCK'
#!/bin/bash
set -eu
if [[ -e $T/check-stdin ]] && IFS= read -r line; then echo stdin >> "$T/apt"; exit 100; fi
case " $* " in
    *" update "*) echo update >> "$T/apt"; exit 0;;
    *" install "*) echo install >> "$T/apt";;
    *) exit 2;;
esac
[[ ! -e $T/apt-failed ]] || exit 100
for option do
    case "$option" in
        curl|python3) tool=$option;;
        iproute2) tool=ss;;
        openssh-client) tool=ssh;;
        ca-certificates) tool=ca; echo fixture > "$T/ca.crt";;
        util-linux) rm -f "$T/missing-flock"; tool=runuser;;
        passwd) tool=useradd;;
        mawk) tool=awk;;
        coreutils) rm -f "$T/missing-sha256sum" "$T/missing-mktemp"; tool=timeout;;
        -o|DPkg::*|Acquire::*|-y|--no-install-recommends|--reinstall|install) continue;;
        *) exit 2;;
    esac
    echo "$option" >> "$T/apt"
    rm -f -- "$T/missing-$tool"
done
MOCK
chmod +x "$t/bin/"*
# 始终提供面板基础工具替身，避免测试读取或更改宿主 apt 状态。
ln -s /bin/true "$t/bin/ss"
ln -s /bin/true "$t/bin/ssh"
ln -s /bin/true "$t/bin/sleep"
ln -s /bin/true "$t/bin/flock"
ln -s /bin/true "$t/bin/useradd"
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
grep -Fxq '600' "$t/install-timeouts" || { echo '安装 CLI 未使用默认限时'; exit 1; }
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
[[ ! -s $t/apt ]] || { echo '工具完备时意外执行 apt' >&2; exit 1; }

# 只在客体探测时模拟工具缺失。所有实际命令仍由临时目录的替身处理。
cat > "$t/tool-probe" <<'MOCK'
command() {
  if [[ $1 == -v && -e "$T/missing-$2" ]]; then return 1; fi
  builtin command "$@"
}
mktemp() {
  [[ ! -f $T/missing-mktemp ]] || return 1
  /usr/bin/mktemp "$@"
}
MOCK
reuse() { API_DOWN=1 BASH_ENV="$t/tool-probe" run 18080; }
check_guest_bootstrap() {
    local failed=0
    : > "$t/apt"
    mv "$t/conf/port" "$t/save-port"
    if reuse || ! grep -q '^NEXUS_WSL_ERROR=.*端口' "$t/output"; then
        echo '失败：缺失端口记录时未提供可见的恢复提示'; failed=1
    fi
    mv "$t/save-port" "$t/conf/port"
    touch "$t/missing-runuser" "$t/missing-flock" "$t/missing-awk" "$t/missing-useradd" "$t/missing-timeout" "$t/missing-sha256sum"
    : > "$t/ca.crt"
    if ! reuse || ! diff -u <(printf '%s\n' update install util-linux mawk coreutils ca-certificates | sort) <(sort "$t/apt"); then
        echo '失败：缺少基础系统工具及空证书包未自动补装'; failed=1
    fi
    : > "$t/apt"
    touch "$t/missing-ssh" "$t/check-stdin"
    # 启动器按标准输入发送脚本，APT 子进程不能读走后续的核对步骤。
    if ! cat "$t/guest" | BASH_ENV="$t/tool-probe" bash -s -- 18080 > "$t/output" 2>&1 ||
       grep -Fxq stdin "$t/apt" || ! grep -Fxq NEXUS_WSL_READY=18082 "$t/output"; then
        echo '失败：APT 消耗了经标准输入传入的安装脚本'; failed=1
    fi
    rm "$t/check-stdin"
    touch "$t/slow-cli"
    if reuse || grep -q '^NEXUS_WSL_READY=' "$t/output" || ! grep -q '^NEXUS_WSL_ERROR=.*CLI' "$t/output"; then
        echo '失败：CLI 版本探针没有受限时保护'; failed=1
    fi
    rm "$t/slow-cli"
    mv "$t/conf" "$t/existing-conf"
    : > "$t/requests"
    : > "$t/apt"
    touch "$t/no-dns-once"
    if ! BASH_ENV="$t/tool-probe" run 18080 || ! check_requests "$api" "$api" "https://github.com/$repo/releases/download/$(cat "$t/tag")/install.sh"; then
        echo '失败：首次 DNS 临时失败后没有重试'; failed=1
    fi
    if ! diff -u <(printf '%s\n' update install passwd) "$t/apt"; then
        echo '失败：新装缺少 useradd，未补装 passwd'; failed=1
    fi
    rm -f "$t/conf/managed"
    : > "$t/requests"
    : > "$t/actions"
    : > "$t/apt"
    touch "$t/missing-mktemp"
    if ! BASH_ENV="$t/tool-probe" run 18080 || ! grep -q '^coreutils$' "$t/apt"; then
        echo '失败：新装缺少 mktemp，补装步骤晚于首次使用'; failed=1
    fi
    rm -f "$t/conf/managed"
    : > "$t/requests"
    : > "$t/actions"
    if API_STATUS=503 run 18080 || ! check_requests "$api" "$api" "$api" || [[ -s $t/actions ]]; then
        echo '失败：网络故障未在三次请求后停止'; failed=1
    fi
    ((failed == 0))
}
rm "$t/ca.crt"
touch "$t/missing-ss" "$t/missing-curl" "$t/missing-python3" "$t/missing-ssh"
echo other > "$t/conf/repo"
if reuse || [[ -s $t/apt ]]; then echo '来源不符的面板不应触发依赖安装' >&2; exit 1; fi
echo "$repo" > "$t/conf/repo"
reuse
[[ -s $t/apt ]] || { echo '已安装面板漏检缺失的系统依赖' >&2; exit 1; }
grep -Fxq 'NEXUS_WSL_ACTION=system-tools' "$t/output"
diff -u <(printf '%s\n' update install curl python3 iproute2 openssh-client ca-certificates | sort) <(sort "$t/apt")
: > "$t/apt"
reuse
[[ ! -s $t/apt && ! -s $t/requests && $(wc -l < "$t/actions") == 2 ]] ||
    { echo '依赖补齐后重复安装或再次下载面板' >&2; exit 1; }
touch "$t/missing-ssh" "$t/apt-failed"
if reuse || grep -q '^NEXUS_WSL_READY=' "$t/output"; then echo '依赖安装失败却上报就绪' >&2; exit 1; fi
grep -q '^NEXUS_WSL_ERROR=' "$t/output"
rm "$t/apt-failed"
: > "$t/apt"
reuse
diff -u <(printf '%s\n' update install openssh-client) "$t/apt"
[[ ! -s $t/requests && $(wc -l < "$t/actions") == 2 ]]
echo '通过：已有面板先验证归属、合并补装系统工具、单独修复 SSH、失败重试与无网络复用'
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
touch "$t/install-timeout"
if run 18080 || grep -q '^NEXUS_WSL_READY=' "$t/output" || ! grep -q '^NEXUS_WSL_ERROR=.*CLI' "$t/output"; then
    echo 'CLI 安装超时后错误地上报就绪或缺少错误提示'; exit 1
fi
rm "$t/install-timeout"
NEXUS_WSL_CLI_TIMEOUT=41 run 18080
diff -u <(printf '600\n600\n41\n') "$t/install-timeouts"
echo '通过：CLI 安装默认限时、超时拒绝就绪及自定义限时重试'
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

page="https://github.com/$repo/releases/latest"
tag=$(cat "$t/tag")
base="https://github.com/$repo/releases/download/$tag"
digest=$(sha256sum "$t/download" | cut -d' ' -f1)
printf '%s  install.sh\n' "$digest" > "$t/sums"
reset_install() {
    rm -f -- "$t/conf/managed"
    : > "$t/actions"
    : > "$t/requests"
}
check_limited() {
    reset_install
    run 18080 || { echo "限流后未能从正式发行页完成安装（$1）" >&2; return 1; }
    check_requests "$api" "$page" "$base/SHA256SUMS.txt" "$base/install.sh" || return 1
    grep -Fxq -- "--install --tag $tag --mode live --without-cli --port 18080" "$t/actions" || return 1
    echo "通过：$1"
}
reject_limited() {
    reset_install
    if run 18080 || [[ -e $t/conf/managed || -s $t/actions ]]; then
        echo "不应执行安装脚本：$1" >&2; return 1
    fi
    grep -q '^NEXUS_WSL_ERROR=.' "$t/output"
    shift
    check_requests "$@"
}
failed=0
API_STATUS=403 API_REMAINING=0 check_limited '主限流 403' || failed=$((failed+1))
API_STATUS=403 API_RETRY=25 check_limited '次级限流 403 等待头' || failed=$((failed+1))
API_STATUS=403 API_MESSAGE='API rate limit exceeded for 192.0.2.1.' check_limited '主限流 403 消息' || failed=$((failed+1))
API_STATUS=403 API_MESSAGE='You have exceeded a secondary rate limit.' check_limited '次级限流 403 回执' || failed=$((failed+1))
printf '%s *install.sh\r\n' "$digest" > "$t/sums"
API_STATUS=429 check_limited '429 回执' || failed=$((failed+1))
printf '\357\273\277%s  install.sh\n' "$digest" > "$t/sums"
API_STATUS=429 check_limited 'S62 带 UTF-8 BOM 清单容错' || failed=$((failed+1))
((failed == 0)) || exit 1
API_STATUS=403 reject_limited '普通 403' "$api"
API_STATUS=403 API_RETRY=invalid API_REMAINING=58 reject_limited '无有效限流依据' "$api"
API_STATUS=500 API_REMAINING=0 reject_limited '服务不可用' "$api"
API_STATUS=429 PAGE_STATUS=200 reject_limited '网页没有重定向' "$api" "$page"
for location in "https://github.com/other/repo/releases/tag/$tag" "https://example.invalid/$repo/releases/tag/$tag" \
    "https://github.com/$repo/releases/tag/v91.2.4-beta" "https://github.com/$repo/releases/tag/v91.2.04" \
    "https://github.com/$repo/releases/tag/$tag?preview=1"; do
    API_STATUS=429 PAGE_LOCATION="$location" reject_limited '不是同仓正式标签' "$api" "$page"
done
API_STATUS=429 SUMS_DOWN=1 reject_limited '清单下载失败' "$api" "$page" "$base/SHA256SUMS.txt"
for entries in "$digest  other.sh" "bad-hash  install.sh" "$digest  install.sh\n$digest *install.sh" \
    "$digest  install.sh\nbad-hash  install.sh"; do
    printf '%b\n' "$entries" > "$t/sums"
    API_STATUS=429 reject_limited '清单项无效或不唯一' "$api" "$page" "$base/SHA256SUMS.txt"
done
printf '%064d  install.sh\n' 0 > "$t/sums"
API_STATUS=429 reject_limited '安装器摘要不符' "$api" "$page" "$base/SHA256SUMS.txt" "$base/install.sh"
printf '%s  install.sh\n' "$digest" > "$t/sums"
API_STATUS=429 INSTALL_DOWN=1 reject_limited '安装器下载失败' "$api" "$page" "$base/SHA256SUMS.txt" "$base/install.sh"
echo '通过：限流与普通错误区分、第一跳锁定同仓标签、同一版本清单和脚本校验'
# 上一条拒绝用例刻意移除了归属标记，先用有效发行件还原已装状态。
check_fresh_install
check_guest_bootstrap
# S62：install.sh 输出「安装器：<中文原因>」失败时，installer_progress 须透传脱敏后的错误原因，而非吞掉细节。
(
  source <(sed -n '/^installer_progress() {$/,/^}$/p' "$guest")
  {
    echo '安装器：系统内存不足，至少需要 512 MB 可用内存。'
    echo '安装器：包含敏感地址 https://token@mirror.invalid/secret 应被丢弃'
  } | installer_progress >"$t/err-progress"
  grep -Fxq 'NEXUS_WSL_ERROR=安装器：系统内存不足，至少需要 512 MB 可用内存。' "$t/err-progress" ||
    { echo "S62 失败：installer_progress 吞掉了安全的安装器错误摘要：$(cat "$t/err-progress")" >&2; exit 1; }
  ! grep -q 'mirror.invalid' "$t/err-progress" ||
    { echo 'S62 失败：含 URL 的错误行未被脱敏过滤' >&2; exit 1; }
)
# S65（S64-A34-05）：当 install.sh 报出具体中文根因（安装器：...）并退出时，绝不被后续泛化 die 覆写。
(
  source <(sed -n '/^die() /p; /^installer_progress() {$/,/^}$/p' "$guest")
  err_flag="$t/s65-err-flag"
  rm -f -- "$err_flag"
  set +e
  (
    set -euo pipefail
    { echo '安装器：检测到原有 /etc/colab-nexus-v2，请沿用其维护方式'; exit 1; } 2>&1 | installer_progress "$err_flag" || {
      if [[ -s $err_flag ]]; then exit 1; fi
      die '安装未完成，处理上面的错误后再次打开云卡安装器即可重试。'
    }
  ) >"$t/s65-err-out" 2>&1
  rc_e=$?
  set -e
  [[ $rc_e != 0 ]] || { echo 'S65 失败：安装失败后未返回非零' >&2; exit 1; }
  err_lines=$(grep -c '^NEXUS_WSL_ERROR=' "$t/s65-err-out")
  [[ $err_lines == 1 ]] || { echo "S65 失败：应仅输出 1 条真实错误摘要而非被泛化 die 覆盖：$(cat "$t/s65-err-out")" >&2; exit 1; }
  grep -Fxq 'NEXUS_WSL_ERROR=安装器：检测到原有 /etc/colab-nexus-v2，请沿用其维护方式' "$t/s65-err-out" ||
    { echo "S65 失败：最终错误内容异常：$(cat "$t/s65-err-out")" >&2; exit 1; }
)
echo '通过：端口缺失提示、基础依赖、标准输入保护、CLI 限时、DNS 重试及 S62/S65 错误摘要防覆写'
