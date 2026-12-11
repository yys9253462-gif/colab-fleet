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
digest=$(sha256sum "$t/download" | cut -d' ' -f1)
sed -e "s|^export PATH=.*|export PATH=$t/bin:/usr/sbin:/usr/bin:/bin|" \
    -e "s|^app=.*|app=$t/app|" -e "s|^conf=.*|conf=$t/conf|" \
    -e "s|/var/lib/colab-nexus-v2-retained|$t/retained|g" \
    -e "s|/run/systemd/system|$t/systemd|g" -e "s|/proc/1/comm|$t/init|g" \
    -e "s|^installer_sha=.*|installer_sha=$digest|" "$guest" > "$t/guest"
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
case "$*" in
    *releases/download*) cp "$T/download" "${!#}";;
    */api/ready) echo '{"ready":true}';;
    */api/health) printf '{"mode":"%s","status":"ok","role":"all","version":"2.1.6"}\n' "${MODE:-live}";;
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
run 18080 || { cat "$t/output"; exit 1; }
grep -Fxq 'NEXUS_WSL_PANEL=18082' "$t/output" || { echo 'CLI 完成前未单独报告面板就绪'; exit 1; }
grep -Fxq 'NEXUS_WSL_PACKAGE=demo-package' "$t/output" && ! grep -q 'mirror.invalid' "$t/output" || { echo '依赖安装信息未正确筛选'; exit 1; }
grep -Fxq 'NEXUS_WSL_FILE=download|pycparser|62 kB' "$t/output" || { echo '实际下载的 wheel 未显示'; exit 1; }
grep -Fxq 'NEXUS_WSL_FILE=cache|jedi|1.6 MB' "$t/output"
grep -Fxq 'NEXUS_WSL_FILE=download|pip|' "$t/output"
grep -Fxq 'NEXUS_WSL_ACTION=cli-unpack' "$t/output"
if grep -Eq 'mirror.invalid|example=query' "$t/output"; then echo '软件源下载地址进入进度'; exit 1; fi
[[ $(tail -n1 "$t/output") == NEXUS_WSL_READY=18082 ]]
grep -Fxq -- '--install --tag v2.1.11 --mode live --without-cli --port 18080' "$t/actions"
run 18080
[[ $(wc -l < "$t/actions") == 2 ]]
mv "$t/conf" "$t/original-conf"
printf '# 附件被替换\n' >> "$t/download"
if run 18080; then echo '错误地执行了摘要不匹配的安装器' >&2; exit 1; fi
[[ $(wc -l < "$t/actions") == 2 ]]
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
echo '通过：首装、实际端口、重复打开、损坏附件、演练模式、监听归属、补装 CLI、重新启动、缺少 systemd、端口校验'
