# 安装与维护

全新安装的命令见[项目首页](../README.md)。下文适用于已经运行安装器，或需要配置域名、升级和排错的用户。

## 访问面板

VPS 安装器和单机 Compose 默认都只在服务器的回环地址提供面板。使用安装器时，在服务器运行 `sudo colab-fleet --status` 查看端口。使用 Compose 时，在源码根目录运行 `docker compose -f deploy/docker-compose.yml port colab-nexus-v2 8765` 查看宿主机端口。

在**自己的电脑**执行以下命令，填入平时登录 VPS 的用户名和地址。保持终端打开，然后访问 `http://127.0.0.1:18765`。示例中的 8765 是服务器端口，请按实际值替换。

```bash
ssh -o ExitOnForwardFailure=yes -N -L 18765:127.0.0.1:8765 用户@VPS地址
```

需要让其他设备通过域名访问时，把域名的 A 记录和已有的 AAAA 记录指向服务器，确认公网可访问 TCP 80 和 443。使用 VPS 安装器时，运行下方命令并换成自己的域名。若尚未设密，安装器会先提示设置管理员口令。使用 Compose 时，先通过 SSH 转发设置口令，再在现有反向代理中为域名添加站点，上游指向面板的宿主机端口。

```bash
sudo colab-fleet --bind-domain panel.example.com
```

## 安装排错

| 遇到的问题 | 下一步 |
| --- | --- |
| 找不到 `curl` | Debian 或 Ubuntu 可运行 `sudo apt-get update && sudo apt-get install -y curl ca-certificates`，再执行首装命令。以 root 登录时可省略 `sudo`。 |
| 提示需要 systemd | 在目标 Linux 终端运行 `ps -p 1 -o comm=`，预期为 `systemd`。WSL2 用户先启用 systemd，重启 WSL 后重试。 |
| 安装包下载或校验失败 | 检查服务器到 GitHub 的连通性。离线安装需重新获取同一版本的 Linux 程序、`install.sh` 和 `SHA256SUMS.txt`。 |
| 面板未就绪或浏览器打不开 | 先查 `sudo colab-fleet --status`。未就绪时看 `sudo journalctl -u colab-nexus-v2 -n 50 --no-pager`。已就绪时按上文核对 SSH 转发的两个端口。 |
| 账号页提示找不到官方 CLI | 在使用安装器的 VPS 上运行 `sudo colab-fleet --install-cli`。安装时需要访问 Python 软件源。Windows 用户可从[项目首页](../README.md#下载-windows-版)下载云卡图形安装器，待窗口显示云卡面板已就绪后再授权。[官方 CLI 系统要求](https://pypi.org/project/google-colab-cli/) |
| 云卡窗口还在下载依赖 | 首次安装官方 CLI 需要下载 Python 软件包。窗口中「打开面板」可用后即可先设口令。窗口显示云卡面板已就绪后，可到「账号」完成授权。 |
| Windows 启动脚本找不到 EXE | 完整解压 ZIP，将 EXE 和启动脚本放在同一目录。浏览器未自动打开时，复制控制台显示的网址。 |

VPS 首选端口默认为 8765，遇到占用会尝试附近端口，再由系统分配。重复安装和升级沿用已保存的端口。源码构建的单机 Docker 镜像已包含官方 CLI 和 SSH，构建时需要连接镜像仓库、Go 模块源和 Python 软件源。

## 域名与证书

- **Caddy**。安装器可复用标准 Caddyfile。证书尚在签发时，核对 DNS、防火墙和 `sudo journalctl -u caddy -n 50`，然后重新运行绑定命令。
- **Nginx**。安装器可复用 Debian 或 Ubuntu 的标准 `nginx.service`，使用 Certbot 签发，再运行 `nginx -t` 并平滑重载。签发失败先看 `/var/log/letsencrypt/letsencrypt.log`。若提示续期定时器未启用，且本机没有其他 Certbot 续期任务，可运行 `sudo systemctl enable --now certbot.timer`。
- **共享站点或自定义反代**。用 `sudo ss -lntp` 核对 80/443 的监听者。若已有站点占用该域名，换用空闲域名，或在现有反代中添加独立站点。上游填写状态中显示的回环地址。独立容器中的反代需要通过可达的宿主机入口转发。

Nginx 签发或重载失败时，安装器会尝试撤回本次站点改动。用 `sudo nginx -t` 和 `sudo journalctl -u nginx -n 50` 定位问题。若续签时其他站点还有待发布的配置，先处理这些改动，再运行 `sudo colab-fleet --reload-certificate`。用 `sudo colab-fleet --status` 查看证书加载状态。

## 升级与数据位置

在「系统设置 → 常规与关于 → 软件更新」查看新版。官方 VPS 安装和 Windows x64 桌面版支持在面板内安装更新。用菜单安装的 VPS 也可运行以下命令升级到 GitHub 最新正式版。

```bash
sudo colab-fleet --upgrade && sudo colab-fleet --status
```

联网首装通常通过 GitHub API 查询正式版。如果 GitHub 明确返回限流，安装器会从同一仓库的官方发行页确认标签，再按该版本的清单校验下载文件。

重复执行联网升级时，菜单会核对目标正式版的 SHA-256 清单。已装程序、菜单和运行版本都匹配时，直接报告已是当前版，无需重新下载程序。

需要固定版本时，在 `--install` 或 `--upgrade` 后加上 `--tag` 和对应的发行标签。使用 `--assets-dir` 离线安装或升级时，须指定与附件一致的标签。

升级前会检查抢卡和训练任务，备份程序、配置及数据库。新版无法启动或未通过健康检查时，安装器会尝试恢复旧程序。v2.0.1 及更早的官方 VPS 安装在首次升级后需运行一次 `sudo colab-fleet --enable-panel-updates`。Windows 可退出程序再更换 EXE。手工安装及容器部署沿用原有升级方式。

| 安装方式 | 数据位置 |
| --- | --- |
| VPS 安装器 | 数据位于 `/var/lib/colab-nexus-v2`，升级备份位于 `/var/backups/colab-nexus-v2`。卸载菜单会保留业务数据。 |
| Windows 云卡安装器 | 面板在所选 WSL2 发行版中运行，数据和升级备份的位置与 VPS 安装器相同。 |
| Windows 桌面版 | `%LOCALAPPDATA%\ColabNexus\data`。退出程序后可备份整个目录，包含 SQLite 数据及本机保险库文件。 |
| 单机 Compose | `nexus_data` 命名卷保存账号环境和面板数据。 |

已有管理员会话时，可在「系统设置 → 口令与会话」改密。忘记口令时，请在部署面板的机器上执行下面的恢复流程。

## 恢复管理员口令

使用官方 VPS 安装器时，在服务器的 Bash 终端执行下面的命令，核对数据库位置、初始化状态和待撤销会话数。手工安装时，请换成服务实际使用的系统账号、程序和数据库绝对路径。

```bash
sudo -u colab-nexus-svc /opt/colab-nexus-v2/colab-nexus reset-admin-password --check --db-path /var/lib/colab-nexus-v2/nexus_v2.db
```

确认目标后，用密码管理器生成并保存 12～128 个字符的新口令。下面的命令在终端隐藏输入，并通过标准输入交给程序。

```bash
set +x
IFS= read -r -s -p '输入新的管理员口令：' nexus_recovery_password
printf '\n'
printf '%s\n' "$nexus_recovery_password" | sudo -u colab-nexus-svc /opt/colab-nexus-v2/colab-nexus reset-admin-password --password-stdin --db-path /var/lib/colab-nexus-v2/nexus_v2.db
unset nexus_recovery_password
```

PostgreSQL 使用服务原有的 `COLAB_NEXUS_DATABASE_URL`，省略 `--db-path`。SQLite 也可通过 `COLAB_NEXUS_DB_PATH` 或 `COLAB_NEXUS_DATA_DIR` 指定已有数据库。恢复成功后，旧管理员会话失效，使用新口令重新登录。登录页若提示限流，等冷却时间结束后再试。

## 从源码构建

在源码根目录执行。构建 v2.1.30 使用 Go 1.26.10、Node.js 24、pnpm 11.25。发行打包还需要 Python 3.11 或更高版本。

```bash
(cd web && pnpm install --frozen-lockfile --ignore-scripts --prefer-offline && pnpm run build)
go vet -tags "with_quic,with_utls" ./...
go test -count=1 -tags "with_quic,with_utls" ./...
mkdir -p bin
CGO_ENABLED=0 go build -tags "with_quic,with_utls" -trimpath -ldflags="-s -w" -o bin/colab-nexus ./cmd/colab-nexus
./bin/colab-nexus serve
```

接口变更后先运行 `go run -tags "with_quic,with_utls" ./cmd/colab-nexus openapi --out web/src/shared/api/openapi.json`，再到 `web` 目录执行 `pnpm run gen:api` 和 `pnpm run typecheck`。Go 测试依赖编译好的前端资源。

从标签源码打发行包时，完成前端构建后可在 PowerShell 运行 `pwsh -File scripts/build-release.ps1 -Version v2.1.30 -PublicRelease -SkipWeb -SkipOpenAPI`。需要拆开控制面、网关和后台任务时，先配置共享主密钥 `COLAB_NEXUS_MASTER_KEY` 和数据库口令 `NEXUS_PG_PASSWORD`，再使用[多实例 Compose 配置](docker-compose.scaled.yml)。
