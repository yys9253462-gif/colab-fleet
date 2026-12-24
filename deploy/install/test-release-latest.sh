#!/usr/bin/env bash
# 用 GitHub 的本地响应夹具运行实际下载、哈希校验和面板更新复核，不启动服务。
set -euo pipefail
script=$(realpath "${1:-install.sh}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
repo=yys9253462-gif/colab-fleet official_repo=yys9253462-gif/colab-fleet
case $(uname -m) in x86_64) asset=colab-nexus-v2-linux-amd64;; aarch64|arm64) asset=colab-nexus-v2-linux-arm64;; *) exit 77;; esac
mkdir "$work/release"
printf 'fixture binary\n' > "$work/release/$asset"
printf '#!/bin/bash\nexit 0\n' > "$work/release/install.sh"
(cd "$work/release"; sha256sum "$asset" install.sh > SHA256SUMS.txt)
source <(sed -n '/^valid_tag()/p; /^https_get()/,/^install_cli()/ { /^install_cli()/!p; }' "$script")
source <(sed -n '/^process_panel_update()/,/^}$/p' "$script" | sed "s@/run/colab-nexus-v2/install.lock@$work/install.lock@")
say() { printf '%s\n' "$*"; }
die() { printf '安装器：%s\n' "$*" >&2; exit 1; }
require_managed() { :; }
guard_managed_database(){ :; } # 专用 Python 测试覆盖真实配置门禁。
saved() { case "$1" in repo) echo "$repo";; tag) echo v1.0.0;; panel-updates) echo 1;; port) echo 8765;; mode) echo simulation;; esac; }
read_update_request() { echo "$requested_tag"; }
update_result() { printf '%s\n' "$1" > "$tmp/result"; printf '%s\n' "${3:-}" > "$tmp/message"; }
consume_update_request() { :; }
check_database() { :; }
upgrade() { fetch_binary; }
sync_panel_updates() { :; }

# 模拟 curl 对 -f、-L、-o、-D 和 -w 的常规语义，所有 URL 只读取本地夹具。
curl() {
  local url='' out='' headers='' format='' code=200 location='' body='' fail=0 follow=0
  while (($#)); do
    case "$1" in
      -fsSL) fail=1; follow=1;;
      --no-location) follow=0;;
      --no-fail) fail=0;;
      -D|--dump-header) headers=$2; shift;;
      -o|--output) out=$2; shift;;
      -w|--write-out) format=$2; shift;;
      https://*) url=$1;;
    esac
    shift
  done
  printf '%s\n' "$url" >> "$tmp/urls"
  case "$url" in
    "https://api.github.com/repos/$repo/releases/latest")
      code=$api_status
      [[ $code != 000 ]] || return 7
      body=$api_body
      if [[ -n $headers ]]; then
        printf 'HTTP/1.1 %s Fixture\r\n%b\r\n' "$code" "$api_headers" > "$headers"
      fi;;
    "https://github.com/$repo/releases/latest")
      code=$page_status; location=$page_location
      if ((follow)); then printf 'unexpected follow\n' >> "$tmp/urls"; return 47; fi;;
    "https://github.com/$repo/releases/download/$fixture_tag/"*)
      local name=${url##*/}
      case "$name" in "$asset"|install.sh|SHA256SUMS.txt) ;; *) return 22;; esac
      cp "$work/release/$name" "$out"
      if [[ $name == "$asset" && $bad_download == 1 ]]; then echo broken >> "$out"; fi
      return;;
    *) return 22;;
  esac
  if [[ -n $out ]]; then printf '%s' "$body" > "$out"; else printf '%s' "$body"; fi
  format=${format//'%{http_code}'/$code}
  printf '%s' "${format//'%{redirect_url}'/$location}"
  if ((fail && 10#$code >= 400)); then return 22; fi
}

requested_tag=v2.1.9 fixture_tag=v2.1.9
api_ok='{"tag_name":"v2.1.9","draft":false,"prerelease":false}'
full="https://github.com/$repo/releases/tag/v2.1.9"
expect_case() {
  local scenario=$1 outcome=$2 wants_page=$3 entry=${4:-install}
  tmp="$work/$scenario"; mkdir "$tmp"
  tag='' offline='' update_run="$tmp/run"
  if [[ $entry == panel ]]; then
    mkdir -p "$update_run/inbox"; touch "$update_run/inbox/request"
    (process_panel_update) > "$tmp/log" 2>&1
    [[ $(cat "$tmp/result") == "$outcome" ]] || { cat "$tmp/log"; return 1; }
  elif (set -e; fetch_binary) > "$tmp/log" 2>&1; then
    [[ $outcome == succeeded ]] || { echo "意外下载成功：$scenario"; return 1; }
  else
    [[ $outcome == failed ]] || { cat "$tmp/log"; return 1; }
  fi
  [[ $(grep -Fc "https://github.com/$repo/releases/latest" "$tmp/urls" || :) == "$wants_page" ]]
  if [[ $outcome == succeeded ]]; then
    cmp "$tmp/binary" "$work/release/$asset"
    cmp "$tmp/install.sh" "$work/release/install.sh"
  else
    [[ ! -e $tmp/binary ]]
  fi
  echo "通过 $scenario"
}
api_status=200 api_body=$api_ok api_headers='' page_status=302 page_location=$full bad_download=0
expect_case 正常API succeeded 0
api_status=403 api_body='{}' api_headers='X-RateLimit-Remaining: 0\r\n'
expect_case 首装限流 succeeded 1
expect_case 更新时重新核对 succeeded 1 panel
requested_tag=v2.1.8
expect_case 最新版已经变化 failed 1 panel
requested_tag=v2.1.9
bad_download=1
expect_case 固定标签内容校验失败 failed 1
bad_download=0
api_headers='' api_status=429
expect_case 明确429 succeeded 1
api_status=403 api_body='{"message":"API rate limit exceeded for 192.0.2.1."}'
expect_case 官方限流消息 succeeded 1
api_body='{"message":"You have exceeded a secondary rate limit."}'
expect_case 二级限流提示 succeeded 1
api_body='{}' api_headers='Retry-After: 60\r\n'
expect_case 限流等待时间 succeeded 1
api_headers=''
expect_case 普通403 failed 0
api_headers='X-RateLimit-Remaining: 0\r\n\r\nHTTP/1.1 403 Forbidden\r\n'
expect_case 仅中间回执声称限流 failed 0
api_headers=''
for api_status in 401 500 000; do expect_case "API-$api_status" failed 0; done
api_status=200 api_body='not-json'
expect_case 元数据错误 failed 0
api_body='{"tag_name":"v2.1.9","draft":false,"prerelease":true}'
expect_case 预发布 failed 0
api_body='{"tag_name":"v2.1.9"}'
expect_case 缺少正式版标记 failed 0
api_status=429
page_location=https://github.com/other/project/releases/tag/v2.1.9
expect_case 非同仓标签 failed 1
page_location="https://example.invalid/$repo/releases/tag/v2.1.9"
expect_case 非同源标签 failed 1
page_location="$full-rc.1"
expect_case 候选标签 failed 1
page_location="$full?view=1"
expect_case 标签附加查询参数 failed 1
page_location=$full page_status=200
expect_case 缺少跳转 failed 1
page_status=302
cp "$work/release/SHA256SUMS.txt" "$work/sums"
printf 'invalid-digest  %s\n' "$asset" >> "$work/release/SHA256SUMS.txt"
expect_case 一个正确和一个无效摘要 failed 1
awk '$2!="install.sh"' "$work/sums" > "$work/release/SHA256SUMS.txt"
expect_case 安装脚本缺少摘要 failed 1
cat "$work/sums" "$work/sums" > "$work/release/SHA256SUMS.txt"
expect_case 重复的有效摘要 failed 1
sed 's/  / */' "$work/sums" > "$work/release/SHA256SUMS.txt"
expect_case 标准二进制摘要 succeeded 1
sed 's/$/\r/' "$work/sums" > "$work/release/SHA256SUMS.txt"
expect_case S62_CRLF摘要清单 succeeded 1
printf '\357\273\277' | cat - "$work/sums" > "$work/release/SHA256SUMS.txt"
expect_case S62_BOM摘要清单 succeeded 1
cp "$work/sums" "$work/release/SHA256SUMS.txt"
repo=YYS9253462-GIF/COLAB-FLEET
expect_case 同仓名称大小写 succeeded 1
repo=example/project api_status=200 fixture_tag=2026.12
api_body='{"tag_name":"2026.12","draft":false,"prerelease":false}'
expect_case 自定义仓已有正式标签 succeeded 0

# 验证面板一键更新将模型部署忙碌与 SQLite 备份完整性失败的真实中文原因透传至更新状态。
repo=yys9253462-gif/colab-fleet api_status=200 api_body=$api_ok api_headers='' fixture_tag=v2.1.9 requested_tag=v2.1.9 bad_download=0
check_database() { echo '存在进行中的模型部署或停止任务，本次操作已停止。' >&2; return 1; }
expect_case 面板更新透传模型部署忙碌 failed 0 panel
grep -Fq '存在进行中的模型部署或停止任务' "$work/面板更新透传模型部署忙碌/message"
check_database() { echo 'SQLite 备份未通过完整性校验。' >&2; return 1; }
expect_case 面板更新透传备份完整性失败 failed 0 panel
grep -Fq 'SQLite 备份未通过完整性校验' "$work/面板更新透传备份完整性失败/message"

# 15-F-08：超 350 字节中文报错按 UTF-8 字符安全截断不抛编码崩溃，并透传续签钩子报错。
(
  source <(sed -n '/^update_result() {$/,/^}$/p' "$script")
  update_state="$work/utf8-state"
  mkdir -p "$update_state"
  check_database() { :; }
  upgrade() {
    python3 -I - <<'PY' >&2
print("安装器：升级失败，旧程序已还原但健康检查仍异常。" + "数据库备份路径与详细排障说明" * 40)
PY
    return 1
  }
  tmp="$work/utf8-long"; mkdir -p "$tmp"
  tag='' offline='' update_run="$tmp/run"
  mkdir -p "$update_run/inbox"; touch "$update_run/inbox/request"
  process_panel_update >"$tmp/log" 2>&1
  python3 -I - "$update_state/status.json" <<'PY'
import json, pathlib, sys
rec = json.loads(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"))
assert rec["status"] == "failed", rec
assert rec["message"].startswith("安装器：升级失败"), rec
assert len(rec["message"]) == 350, len(rec["message"])
assert "\ufffd" not in rec["message"], rec["message"]
PY
  echo '通过 面板更新超长中文报错按字符安全截断并成功写入 UTF-8 状态'
  upgrade() {
    echo 'Certbot 正在运行。请等待续签结束后重新绑定面板域名。' >&2
    return 1
  }
  tmp="$work/renew-busy"; mkdir -p "$tmp"
  update_run="$tmp/run"; mkdir -p "$update_run/inbox"; touch "$update_run/inbox/request"
  process_panel_update >"$tmp/log" 2>&1
  python3 -I - "$update_state/status.json" <<'PY'
import json, pathlib, sys
rec = json.loads(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"))
assert rec["status"] == "failed" and "Certbot 正在运行" in rec["message"], rec
PY
  upgrade() {
    echo '请核对 /etc/letsencrypt/renewal/colab-fleet-demo.conf 中自定义的续签钩子，并将面板证书的 renew_hook 设为 /usr/local/bin/colab-fleet --reload-certificate' >&2
    return 1
  }
  tmp="$work/renew-custom"; mkdir -p "$tmp"
  update_run="$tmp/run"; mkdir -p "$update_run/inbox"; touch "$update_run/inbox/request"
  process_panel_update >"$tmp/log" 2>&1
  python3 -I - "$update_state/status.json" <<'PY'
import json, pathlib, sys
rec = json.loads(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"))
assert rec["status"] == "failed" and "自定义的续签钩子" in rec["message"], rec
PY
  echo '通过 面板更新完整透传 Certbot 占用与自定义续签钩子报错'
)

# S62：finish-panel-update 遇到 status.json 已为同版本 succeeded 时，仅消费请求绝不覆写为 failed。
(
  update_state="$work/finish-state"
  update_run="$work/finish-run"
  mkdir -p "$update_state" "$update_run/inbox"
  source <(sed -n '/^update_result() {$/,/^}$/p; /^consume_update_request() {$/,/^}$/p' "$script")
  read_update_request() { printf 'v2.2.61\n'; }
  printf 'v2.2.61\n' >"$update_run/inbox/request"
  update_result succeeded v2.2.61 '已更新至 v2.2.61，服务健康检查通过。'
  # 提取主分发中 finish-panel-update 分支代码实际运行（SERVICE_RESULT=timeout）。
  finish_snippet=$(python3 -I - "$script" <<'PY'
import pathlib, sys
text = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
block = text.split("  finish-panel-update)\n", 1)[1].split("\n  reload-certificate)", 1)[0]
print(block.rstrip().removesuffix(";;"))
PY
  )
  SERVICE_RESULT=timeout eval "$finish_snippet"
  [[ ! -e $update_run/inbox/request ]] || { echo 'S62 失败：finish-panel-update 未消费残余 request' >&2; exit 1; }
  python3 -I - "$update_state/status.json" <<'PY'
import json, pathlib, sys
rec = json.loads(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"))
assert rec["status"] == "succeeded", f"S62 失败：finish-panel-update 将已成功的更新覆写为 {rec}"
PY
  echo '通过 S62：finish-panel-update 不覆写同版本 succeeded 状态并安全清理残余请求'
)
