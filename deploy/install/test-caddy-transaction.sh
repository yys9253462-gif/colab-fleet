#!/usr/bin/env bash
# 离线验证 install.sh 中 caddy_transaction() 与 cleanup() 的原子写盘、校验前置隔离与失败回滚。
set -euo pipefail
umask 077
script=$(realpath "${1:-$(dirname "$0")/../../install.sh}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

# 公共测试框架：提取真实 caddy_transaction() 与 cleanup()，仅替身化 caddy/systemctl/curl。
run_case() {
  local case_name=$1
  local lab="$work/$case_name"
  mkdir -p "$lab/etc-caddy" "$lab/conf" "$lab/tmp"
  printf '# shared caddy\nexample.org {\n\trespond "ok"\n}\n' >"$lab/etc-caddy/Caddyfile"
  cp "$lab/etc-caddy/Caddyfile" "$lab/Caddyfile.orig"
  printf '8765\n' >"$lab/conf/port"
  printf 'v2.2.61\n' >"$lab/conf/tag"

  local rc=0
  set +e
  (
    set -euo pipefail
    tmp="$lab/tmp"
    conf="$lab/conf"
    caddyfile="$lab/etc-caddy/Caddyfile"
    site="$lab/etc-caddy/colab-nexus-v2.caddy"
    include="import $site"
    marker='星穹算力台 VPS 安装器 1'
    port=8765
    domain='panel.example.test'
    rollback_proxy=0 previously_active=0 previously_enabled=0 had_site=0
    rollback_nginx=0 ip_rollback=0 ip_nginx_challenge='' preserve_tmp=0
    upgrade_phase=none
    export CASE_NAME="$case_name" LAB="$lab" CADDYFILE="$caddyfile" SITE="$site"

    source <(sed -n '/^say() /p; /^die() /p; /^saved() /p; /^save() /p; /^cleanup() {$/,/^}$/p; /^caddy_transaction() {$/,/^}$/p' "$script")
    trap cleanup EXIT

    occupied() { return 1; }
    systemctl() {
      printf '%s\n' "$*" >>"$lab/systemctl.calls"
      case "$1" in
        is-enabled) return 0 ;;
        is-active) return 0 ;;
        show) echo "$$" ;;
        reload)
          if [[ $case_name == reload-fail && ! -e $lab/reload-failed-once ]]; then
            touch "$lab/reload-failed-once"
            return 1
          fi
          return 0
          ;;
        *) return 0 ;;
      esac
    }
    curl() {
      # 返回与 caddy adapt 匹配的空运行配置 JSON
      local out=''
      while (($#)); do
        if [[ $1 == -o ]]; then out=$2; shift; fi
        shift
      done
      printf '{"apps":{"http":{}}}\n' >"$out"
    }
    caddy() {
      local sub=$1; shift
      local cfg=''
      while (($#)); do
        if [[ $1 == --config ]]; then cfg=$2; shift; fi
        shift
      done
      if [[ $sub == adapt ]]; then
        printf '{"apps":{"http":{}}}\n'
        return 0
      fi
      if [[ $sub == validate ]]; then
        printf '%s\n' "$cfg" >>"$lab/validate.configs"
        # 核心不变量：caddy validate 执行瞬间，不得直接校验线上主配置，且线上文件必须仍与操作前完全一致！
        if [[ $cfg == "$caddyfile" ]]; then
          printf 'VIOLATION: validated live Caddyfile directly\n' >>"$lab/violations"
        fi
        if [[ -f $lab/expected-live-before ]] && ! cmp -s "$caddyfile" "$lab/expected-live-before"; then
          printf 'VIOLATION: live Caddyfile modified before caddy validate\n' >>"$lab/violations"
        fi
        if [[ -f $lab/expected-site-absent && -e $site ]]; then
          printf 'VIOLATION: live site created before caddy validate\n' >>"$lab/violations"
        fi
        if [[ $case_name == validate-fail ]]; then
          return 1
        fi
        return 0
      fi
      return 0
    }
    # 替身化 /proc/$$/cmdline 检查（精确匹配传入 "$current_pid" "$caddyfile" 的调用，其余直通真实 python3）
    python3() {
      if [[ $# -ge 4 && $1 == -I && $2 == - && $3 == "$$" && $4 == "$caddyfile" ]]; then
        cat >/dev/null
        return 0
      fi
      command python3 "$@"
    }

    case "$case_name" in
      validate-fail)
        cp "$caddyfile" "$lab/expected-live-before"
        touch "$lab/expected-site-absent"
        caddy_transaction add
        ;;
      add-and-remove)
        cp "$caddyfile" "$lab/expected-live-before"
        touch "$lab/expected-site-absent"
        caddy_transaction add
        rm -f "$lab/expected-site-absent"
        cp "$caddyfile" "$lab/expected-live-before"
        caddy_transaction remove
        ;;
      reload-fail)
        cp "$caddyfile" "$lab/expected-live-before"
        touch "$lab/expected-site-absent"
        caddy_transaction add
        ;;
    esac
  ) >"$lab/out.log" 2>&1
  rc=$?
  set -e
  printf '%s' "$rc"
}

# 1) add 阶段 caddy validate 失败：绝不触碰线上 Caddyfile 与 site，且不残留临时文件。
rc=$(run_case validate-fail)
[[ $rc != 0 ]] || { echo 'S62 失败：validate-fail 应返回非零退出码' >&2; exit 1; }
[[ -f $work/validate-fail/validate.configs && $(wc -l <"$work/validate-fail/validate.configs") == 1 ]] ||
  { echo 'S62 失败：validate-fail 未真正执行到 caddy validate（防止前置早退假绿）' >&2; cat "$work/validate-fail/out.log" >&2; exit 1; }
[[ ! -e $work/validate-fail/violations ]] || { cat "$work/validate-fail/violations" >&2; exit 1; }
cmp -s "$work/validate-fail/etc-caddy/Caddyfile" "$work/validate-fail/Caddyfile.orig" ||
  { echo 'S62 失败：validate 失败后线上 Caddyfile 被修改' >&2; exit 1; }
[[ ! -e $work/validate-fail/etc-caddy/colab-nexus-v2.caddy ]] ||
  { echo 'S62 失败：validate 失败后残留了站点文件' >&2; exit 1; }
leftovers=$(find "$work/validate-fail/etc-caddy" -maxdepth 1 -name '.*fleet*' -o -name '.*validate*' | wc -l)
[[ $leftovers == 0 ]] || { echo "S62 失败：validate 失败后残留临时文件（$leftovers 个）" >&2; exit 1; }
echo '通过 S62-Caddy-1：add 校验前置隔离，validate 失败时线上文件零触碰且无临时文件残留'

# 2) add 成功后再 remove：两次操作均在临时副本上先 validate 再原子替换。
rc=$(run_case add-and-remove)
[[ $rc == 0 ]] || { echo "S62 失败：add-and-remove 异常退出（rc=$rc）" >&2; cat "$work/add-and-remove/out.log" >&2; exit 1; }
[[ ! -e $work/add-and-remove/violations ]] || { cat "$work/add-and-remove/violations" >&2; exit 1; }
[[ $(wc -l <"$work/add-and-remove/validate.configs") == 2 ]] || { echo 'S62 失败：add+remove 应触发两次临时配置校验' >&2; exit 1; }
[[ ! -e $work/add-and-remove/etc-caddy/colab-nexus-v2.caddy ]]
! grep -Fq 'colab-nexus-v2.caddy' "$work/add-and-remove/etc-caddy/Caddyfile"
grep -Fq 'example.org' "$work/add-and-remove/etc-caddy/Caddyfile"
echo '通过 S62-Caddy-2：add 与 remove 均先校验临时副本再原子替换主配置与站点文件'

# 3) add 校验通过但 systemctl reload 失败：cleanup() 原子还原原主配置与删除新建站点。
rc=$(run_case reload-fail)
[[ $rc != 0 ]] || { echo 'S62 失败：reload-fail 应返回非零退出码' >&2; exit 1; }
[[ ! -e $work/reload-fail/violations ]] || { cat "$work/reload-fail/violations" >&2; exit 1; }
cmp -s "$work/reload-fail/etc-caddy/Caddyfile" "$work/reload-fail/Caddyfile.orig" ||
  { echo 'S62 失败：reload 失败后未还原原 Caddyfile' >&2; exit 1; }
[[ ! -e $work/reload-fail/etc-caddy/colab-nexus-v2.caddy ]] ||
  { echo 'S62 失败：reload 失败后未删除新建站点文件' >&2; exit 1; }
echo '通过 S62-Caddy-3：reload 失败时 cleanup() 原子还原共享 Caddyfile 并清理新建站点'

# 4) S65（S64-A34-04 & SE3-03）：Caddy 原停服时 remove 绝不反向 enable --now；add 生成站点含 -Server/-Via/?HSTS includeSubDomains。
(
  lab="$work/s65-remove-stopped"
  mkdir -p "$lab/etc-caddy" "$lab/conf" "$lab/tmp"
  marker='星穹算力台 VPS 安装器 1'
  site="$lab/etc-caddy/colab-nexus-v2.caddy"
  caddyfile="$lab/etc-caddy/Caddyfile"
  include="import $site"
  printf '# %s\npanel.example.test {\n\treverse_proxy 127.0.0.1:8765\n}\n' "$marker" >"$site"
  printf 'example.org {\n\trespond "ok"\n}\n%s\n' "$include" >"$caddyfile"
  printf 'panel.example.test\n' >"$lab/conf/domain"
  (
    set -euo pipefail
    tmp="$lab/tmp" conf="$lab/conf" port=8765 domain='panel.example.test'
    rollback_proxy=0 previously_active=0 previously_enabled=0 had_site=0
    rollback_nginx=0 ip_rollback=0 ip_nginx_challenge='' preserve_tmp=0 upgrade_phase=none
    source <(sed -n '/^say() /p; /^die() /p; /^saved() /p; /^save() /p; /^cleanup() {$/,/^}$/p; /^caddy_transaction() {$/,/^}$/p' "$script")
    occupied() { return 1; }
    caddy() { [[ $1 == adapt ]] && printf '{"apps":{"http":{}}}\n' || return 0; }
    systemctl() {
      printf '%s\n' "$*" >>"$lab/systemctl.calls"
      [[ $1 == is-enabled || $1 == is-active ]] && return 1
      return 0
    }
    caddy_transaction remove
  )
  ! grep -Fq 'enable --now caddy' "$lab/systemctl.calls" ||
    { echo "S65-Caddy 失败：停服状态下 remove 反向执行了 systemctl enable --now caddy：$(cat "$lab/systemctl.calls")" >&2; exit 1; }
  echo '通过 S65-Caddy-1：停服状态下移除站点绝不反向启动并启用 Caddy'

  lab2="$work/s65-add-headers"
  mkdir -p "$lab2/etc-caddy" "$lab2/conf" "$lab2/tmp"
  printf 'example.org {\n\trespond "ok"\n}\n' >"$lab2/etc-caddy/Caddyfile"
  (
    set -euo pipefail
    tmp="$lab2/tmp" conf="$lab2/conf" port=8765 domain='panel.example.test'
    caddyfile="$lab2/etc-caddy/Caddyfile" site="$lab2/etc-caddy/colab-nexus-v2.caddy"
    include="import $site" marker='星穹算力台 VPS 安装器 1'
    rollback_proxy=0 previously_active=0 previously_enabled=0 had_site=0
    rollback_nginx=0 ip_rollback=0 ip_nginx_challenge='' preserve_tmp=0 upgrade_phase=none
    source <(sed -n '/^say() /p; /^die() /p; /^saved() /p; /^save() /p; /^cleanup() {$/,/^}$/p; /^caddy_transaction() {$/,/^}$/p' "$script")
    occupied() { return 1; }
    caddy() { [[ $1 == adapt ]] && printf '{"apps":{"http":{}}}\n' || return 0; }
    systemctl() { [[ $1 == is-enabled || $1 == is-active ]] && return 1 || return 0; }
    caddy_transaction add
  )
  grep -Fq -- '-Server' "$lab2/etc-caddy/colab-nexus-v2.caddy" &&
    grep -Fq -- '-Via' "$lab2/etc-caddy/colab-nexus-v2.caddy" &&
    grep -Fq -- '?Strict-Transport-Security "max-age=31536000; includeSubDomains"' "$lab2/etc-caddy/colab-nexus-v2.caddy" ||
    { echo "S65-Caddy 失败：生成站点缺少 -Server/-Via/?HSTS includeSubDomains：$(cat "$lab2/etc-caddy/colab-nexus-v2.caddy")" >&2; exit 1; }
  echo '通过 S65-Caddy-2：生成站点包含隐藏代理指纹（-Server/-Via）及条件式子域 HSTS'
)
