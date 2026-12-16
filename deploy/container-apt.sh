#!/bin/sh
# 只调整 Debian 官方源的传输方式，保留发行套件、组件和签名密钥配置。
set -eu
export DEBIAN_FRONTEND=noninteractive

set_mirrors() {
    for file in /etc/apt/sources.list /etc/apt/sources.list.d/*.list /etc/apt/sources.list.d/*.sources; do
        [ -f "$file" ] || continue
        sed -i -E \
            -e "s#https?://(deb|security)[.]debian[.]org/debian-security([/[:space:]]|$)#$2/debian-security\\2#g" \
            -e "s#https?://(deb|ftp)[.]debian[.]org/debian([/[:space:]]|$)#$1/debian\\2#g" \
            "$file"
    done
}

run_container_apt() {
    apt-get -o Acquire::Retries=2 -o Acquire::https::Timeout=15 -o Acquire::http::Timeout=15 "$@"
}

install_system_packages() {
    echo "正在更新 Debian 软件包索引"
    # APT 默认可能把索引下载失败当作警告继续安装，空索引随后会误报找不到软件包。
    if ! run_container_apt update --error-on=any; then
        echo "无法更新 Debian 软件包索引，请查看上方第一条 APT 错误。" >&2
        return 1
    fi
    echo "正在安装 OpenSSH 客户端、CA 证书和时区数据"
    if ! run_container_apt install -y --no-install-recommends ca-certificates openssh-client tzdata; then
        echo "Debian 软件包安装失败，请查看上方的下载或安装错误。" >&2
        return 1
    fi
}

primary=https://deb.debian.org
for mirror in primary backup http; do
    case "$mirror" in
        primary) set_mirrors "$primary" "$primary" ;;
        backup)
            echo "改用 Debian 官方 HTTPS 备用源重试。" >&2
            set_mirrors https://ftp.debian.org https://security.debian.org
            ;;
        http)
            echo "最后一次尝试临时使用 Debian 官方 HTTP 源，仍校验 Release 签名。" >&2
            set_mirrors http://deb.debian.org http://deb.debian.org
            ;;
    esac
    if install_system_packages; then
        set_mirrors "$primary" "$primary"
        rm -rf /var/lib/apt/lists/*
        exit 0
    fi
    rm -rf /var/lib/apt/lists/*
done
echo "请检查构建容器的 DNS、HTTPS 出站和代理设置，再核对系统时间与磁盘空间。未继续安装 Colab CLI。" >&2
exit 100
