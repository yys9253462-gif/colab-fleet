#!/usr/bin/env bash
# 在独立目录运行菜单参数解析，丢弃 root 检查之后的所有服务、数据库和删除逻辑。
set -euo pipefail
src=$(realpath "${1:-$(dirname "$0")/../../install.sh}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$work"
export HOME="$work" TERM=xterm-256color TMPDIR="$work"
unset NO_COLOR
grep -q '^\[\[ \$EUID == 0 \]\]' "$src"
sed -e '/^\[\[ \$EUID == 0 \]\]/,$d' \
    -e 's|^app=.*|app=$PWD/app|' \
    -e 's|^conf=.*|conf=$PWD/conf|' \
    -e 's|^data=.*|data=$PWD/data|' \
    -e 's|^retained_marker=.*|retained_marker=$PWD/retained|' \
    -e 's|^retained_mode=.*|retained_mode=$PWD/retained-mode|' \
    -e 's|^menu_cmd=.*|menu_cmd=$PWD/bin/colab-fleet|' \
    -e 's|^unit=.*|unit=$PWD/test.service|' \
    -e 's|^service=.*|service=fixture.service|' \
    -e 's|^user=.*|user=fixture-nexus-user|' \
    -e "s|/var/backups/colab-nexus-v2|$work/backups|g" \
    -e "s|/etc/|$work/etc/|g;s|/opt/|$work/opt/|g;s|/run/|$work/run/|g" \
    -e "s|/usr/local/|$work/local/|g;s|/var/lib/|$work/lib/|g" "$src" >menu.sh
echo 'exit 90' >>menu.sh
! grep -Eq '^(lock_installer|remove_install|purge_install)\(\)' menu.sh || exit 1
bash -n menu.sh
failures=0
check() {
    if "$@"; then echo "通过 $1"; else echo "失败 $1" >&2; failures=$((failures+1)); fi
}
plan() {
    printf '%s' "$1" | timeout 6 script -qec 'bash ./menu.sh --dry-run' /dev/null >out
}
plain() { ! grep -q $'\033' out; }
groups() {
    TERM=dumb plan $'0\n' && plain &&
        grep -q '星穹算力台' out && grep -q '安装与管理' out &&
        grep -q '安装与访问' out && grep -q '维护' out && grep -q '危险操作' out &&
        grep -q '6.*保留' out && grep -q '7.*彻底卸载' out && grep -q '0.*退出' out
}
colors() {
    plan $'0\n' && grep -q $'\033\\[' out &&
        NO_COLOR=1 plan $'0\n' && plain &&
        TERM=dumb plan $'0\n' && plain
}
preview() {
    bash ./menu.sh --purge --dry-run </dev/null >out 2>&1 &&
        plain && grep -q '操作 purge' out && grep -q '数据库' out && grep -q '备份' out
}
noninteractive_refused() {
    # 仅运行菜单解析器；若参数走到实际分派处会收到哨兵 90。
    bash ./menu.sh --purge </dev/null >out 2>&1 && return 1
    [[ $? == 1 ]] && grep -q '终端' out && ! grep -q '操作 purge' out
}
installed() {
    TERM=dumb plan $'\n' && grep -q '操作 status' out &&
        grep -q '8.*IP' out && grep -q '9.*Let.s Encrypt' out &&
        grep -q 'v9.8.7' out && grep -q '19177' out && grep -q 'menu.example.test' out
}
invalid_choice() {
    TERM=dumb plan $'11\n0\n' && grep -q '0 至 9' out && ! grep -q '操作 ' out
}
preserve() {
    TERM=dumb plan $'6\nyes\n' && grep -q '操作 remove' out &&
        ! grep -q '操作 purge' out &&
        bash ./menu.sh --remove --dry-run </dev/null >out &&
        grep -q '操作 remove' out && ! grep -q '操作 purge' out
}
purge_confirm() {
    TERM=dumb plan $'7\nDELETE\n' && grep -q '操作 purge' out &&
        grep -q '数据库' out && grep -q '备份' out
}
purge_cancel() {
    local answer rc
    for answer in $'\n' $'yes\n' $'delete\n' $'DELETE extra\n' $'\004'; do
        rc=0
        TERM=dumb plan $'7\n'"$answer" || rc=$?
        [[ $rc == 0 || $rc == 1 ]] && grep -q 'DELETE' out &&
            ! grep -Eq '操作 (remove|purge)' out || return 1
    done
}
retained_data() {
    TERM=dumb plan $'0\n' && grep -Eq '保留了|已保留|留存数据|保留数据.*(重装|恢复|重新安装)|已卸载' out &&
        ! grep -q '首次使用请选' out && purge_confirm
}
restore_private() {
    TERM=dumb plan $'1\nn\n19177\n' &&
        grep -q '操作 install.*回环端口 19177.*域名 无' out &&
        ! grep -q 'https://.*:8443' out
}
check groups
check invalid_choice
check colors
check preview
check noninteractive_refused
mkdir conf data
echo '星穹算力台 VPS 安装器 1' >conf/managed
echo live >conf/mode
echo v9.8.7 >conf/tag
echo 19177 >conf/port
echo menu.example.test >conf/domain
check installed
check preserve
check purge_confirm
check purge_cancel
mv conf/managed retained
mv conf/mode retained-mode
mv conf old-conf
check retained_data
check restore_private
(( failures == 0 ))
