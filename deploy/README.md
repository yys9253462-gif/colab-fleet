# 安装与维护

全新安装的命令见[项目首页](../README.md)。下文适用于已经运行安装器，或需要配置域名、升级和排错的用户。

SSH 终端运行首页的一行命令即可进入中文菜单。选 **1** 安装。绑定域名时输入 `y` 后填域名，或回车跳过，再选择公网 IP 访问或仅用 SSH 转发。

已安装的服务器运行 `sudo colab-fleet`，root 用户省略 `sudo`。选 **2** 配置域名，选 **3** 查看状态和访问地址，选 **8** 开启或关闭公网 IP 访问，选 **9** 申请或检查 IP 证书。旧菜单没有选项 9 时，先按[安全升级过渡](#升级与数据位置)取得并核验新版安装器，再选 **4** 升级。升级会保留当前访问范围。

首页短命令运行本仓库的[引导脚本](../i)。它锁定同仓库正式发行标签，下载该标签的校验清单和 install.sh，校验摘要后才打开菜单。同源校验用于发现传输或文件错配，独立真实性核验仍请使用可信发行摘要。

自动化部署和 Windows 启动器使用 `--install` 跳过菜单，不会自动开启公网 IP 访问。自动化部署可传 `--domain panel.example.com` 指定域名。首次开放公网前须完成管理员口令初始化。

## 访问面板

### 公网 IP 访问

在 VPS 交互菜单中首次安装、跳过域名绑定后，公网 IP 访问默认选 `y`。只想通过 SSH 访问时选 `n`，无需额外放行面板端口。

1. 核对云服务商显示的公网 IPv4。面板 HTTPS 端口默认 `8443`，建议在云安全组和防火墙中仅允许自己的来源 IP 访问。无需开放本地 HTTP 端口（通常为 `8765`）。
2. 除面板端口外，还需放行实际使用的验证端口。安装器优先尝试 TCP `80`，无法监听时改用 TCP `443`，只在验证时监听。两个端口都被占用时，自动查找已有网站的静态目录，见下方表格。安装器不会停止网站、容器或改动防火墙。
3. 阅读 [Let's Encrypt 订户协议](https://letsencrypt.org/repository/)，按提示同意后自动申请，公网 IP 会进入公开的证书透明度日志。希望使用自签证书时在此处选 `n`。离线安装先使用自签证书。
4. 首次启用入口须在 SSH 终端设置管理员口令。安装结束后，选 **3** 核验证书状态，再打开菜单显示的 `https://公网IPv4:端口`。签发正式证书后，模型客户端继续使用同一地址加 `/v1`。

**已有自签证书**的用户可以直接选 **9** 启用自动签发。无需关闭 IP 入口或重新部署模型。首次签发失败会保留自签入口，此时浏览器仍可能警告，建议先用 SSH 转发。若需核对自签证书，请逐位比较浏览器与 SSH 菜单中的 SHA-256 指纹，无法确认时不要输入口令。

**自动续期**由面板内置 ACME 客户端和 systemd 定时器完成，无需额外安装 Certbot。[IP 证书有效期为 160 小时](https://letsencrypt.org/2026/01/15/6day-and-ip-general-availability/)。定时器每天 0、6、12、18 时检查，启动后也会补查，随机延迟最多 15 分钟。剩余有效期不超过 60 小时才重新申请。新证书通过校验后由面板热加载，失败则保留原证书并在下次检查时重试。证书已过期时，HTTPS 会拒绝连接，成功续期后恢复。

**宿主机 Nginx 提示“站点待恢复”时**，先用菜单 **3** 核对面板证书。若已提示“证书已生效”，无需重新申请。请先审阅尚未发布的站点改动，确认临时验证片段已清理，再执行 `sudo nginx -t && sudo systemctl reload nginx`。若安装器发现配置变动，会停止自动重载，避免一并发布其他站点的改动。

**验证端口被占用怎么办？** 旧版请按[安全升级过渡](#升级与数据位置)先升级，重新运行 `sudo colab-fleet`，再选 **9 → 1**。菜单会显示本机端口监听状态。新安装默认使用自动选择，旧版未保存验证方式的定时任务也会自动选择。

| 菜单 9 中的选项 | 适用条件 |
| --- | --- |
| **1 自动** | 优先绑定 80，无法绑定则尝试 443。两个端口均被占用时，依次自动复用已有网站目录、通过宿主机/Docker Caddy 本机管理接口零停机内存协作，或对宿主机标准 Nginx 临时挂载公网 IP 验证片段（签完即自动还原）。 |
| **2 只用 80** | TCP 80 空闲且公网可直达，使用 HTTP-01。 |
| **3 只用 443** | TCP 443 空闲且公网可直达，使用 TLS-ALPN-01。适合 80 被占用或服务商屏蔽 80 的情况。 |
| **4 手动指定网站目录** | 供已有自定义路径的用户使用。填写宿主机上现有的网站根目录，例如 `/var/www/html`。 |
| **5 只自动复用网站** | 直接查找公网 80 对应的网站，无需填写目录，不尝试监听任何端口。适合已有网站且 443 未对公网放行的情况。 |
| **6 反代转发协作** | 免建目录、免重建容器。适用于 Docker Nginx、Nginx Proxy Manager、Traefik、HAProxy、1Panel 或关闭管理接口的 Caddy 等纯反代，由现有反代将 `http://公网IP/.well-known/acme-challenge/` 转发至本机校验端口（如 `127.0.0.1:18080` 或容器网桥地址 `172.x.0.1:18080`）。 |
| **7 仅用 Caddy 零停机内存协作** | 现有宿主机或 Docker Caddy 的本机管理接口可用时使用，验证后撤回临时规则。 |

本机端口空闲不代表公网可达。请在安全组及防火墙放行所选端口，确认公网流量直达本机同一端口。自动模式在提交订单前选择端口，若 80 可监听但公网被拦截，请选 **9 → 3**，不要反复下单。证书机构只接受[规定的验证端口](https://letsencrypt.org/docs/challenge-types/)，不能用面板的 `8443` 代替。改变验证方式不用重启面板，定时续期会沿用你的设置。

**纯反代机器如何做到零停机、免重建容器？**
- **Caddy（宿主机或 Docker 容器）**：默认启用本机管理接口（`127.0.0.1:2019`）时，自动模式会在验证窗口内经内存接口临时挂接单条仅匹配本次公网 IP 与随机令牌的验证路由（保留原有所有域名的 HTTPS 跳转），验证结束后立即无痕撤回，不修改磁盘 `Caddyfile`、不重启容器。
- **宿主机标准 Nginx**：自动模式复用与绑定域名同等的安全布局校验，临时写入独立 `server_name 公网IP` 验证片段并平滑重载，签完立即删除并重载还原。
- **其他容器或自定义反代**：选择 **9 → 6 反代转发协作**，按菜单生成的 5 行配置片段将 `/.well-known/acme-challenge/` 转发至本机校验端口；下单前会自动经公网 IP 80 端口回读随机探针，确认转发打通后才申请证书。

可运行 `sudo systemctl status colab-fleet-ip-renew.timer` 查看下次检查时间，用 `sudo journalctl -u colab-fleet-ip-renew.service -n 30` 查看最近记录。已同意协议并启用公网 IP 后，自动化部署可执行 `sudo colab-fleet --ip-certificate --agree-tos --ip-validation auto`。也可将 `auto` 换成 `http`、`alpn`、`reuse`、`caddy`、`webroot`（需 `--ip-webroot`）或 `relay`（需 `--ip-relay-listen 127.0.0.1:18080`）。日常检查使用 `sudo colab-fleet --renew-ip-certificate`。

选 **8** 开关 IP 入口会短暂重启面板服务，关闭会移除该入口专用的证书和续期配置。更换公网 IP 后，请关闭再开启入口并重新申请。域名入口独立管理，不再使用 IP 入口时请同时收回不需要的入站规则。

### SSH 转发

使用 VPS 安装器时，在服务器运行 `sudo colab-fleet --status` 查看回环端口。单机 Compose 默认只在服务器回环地址提供面板，可在源码根目录运行 `docker compose -f deploy/docker-compose.yml port colab-nexus-v2 8765` 查看宿主机端口。

在**自己的电脑**执行以下命令，填入平时登录 VPS 的用户名和地址。保持终端打开，然后访问 `http://127.0.0.1:18765`。示例中的 8765 是服务器端口，请按实际值替换。

```bash
ssh -o ExitOnForwardFailure=yes -N -L 18765:127.0.0.1:8765 用户@VPS地址
```

### 域名访问

把域名的 A 记录和已有的 AAAA 记录指向服务器，确认公网可访问 TCP 80 和 443。使用 VPS 安装器时，运行下方命令并换成自己的域名。若尚未设密，安装器会先提示设置管理员口令。使用 Compose 时，先通过 SSH 转发设置口令，再在现有反向代理中为域名添加站点，上游指向面板的宿主机端口。

```bash
sudo colab-fleet --bind-domain panel.example.com
```

## 安装排错

| 遇到的问题 | 下一步 |
| --- | --- |
| 找不到 `curl` | Debian 或 Ubuntu 可运行 `sudo apt-get update && sudo apt-get install -y curl ca-certificates`，再执行首装命令。以 root 登录时可省略 `sudo`。 |
| 提示需要 systemd | 在目标 Linux 终端运行 `ps -p 1 -o comm=`，预期为 `systemd`。WSL2 用户先启用 systemd，重启 WSL 后重试。 |
| 安装包下载或校验失败 | 检查服务器到 GitHub 的连通性。离线安装需重新获取同一版本的 Linux 程序、`install.sh` 和 `SHA256SUMS.txt`。 |
| 面板未就绪或浏览器打不开 | 先查 `sudo colab-fleet --status`。未就绪时看 `sudo journalctl -u colab-nexus-v2 -n 50 --no-pager`。已就绪时，公网 IP 访问请核对 HTTPS 地址、入站端口和允许的来源 IP，SSH 转发请核对本机和服务器端口。 |
| 账号页提示找不到官方 CLI | 在使用安装器的 VPS 上运行 `sudo colab-fleet --install-cli`。安装时需要访问 Python 软件源。Windows 用户可从[项目首页](../README.md#下载-windows-版)下载统一启动器，待窗口显示云卡面板已就绪后再授权。[官方 CLI 系统要求](https://pypi.org/project/google-colab-cli/) |
| 云卡窗口还在下载依赖 | 首次安装官方 CLI 需要下载 Python 软件包。窗口中「打开面板」可用后即可先设口令。窗口显示云卡面板已就绪后，可到「账号」完成授权。 |
| Windows 没有自动打开网页 | 双击统一启动器后查看窗口中的阶段和提示。面板就绪后可点「打开面板」，或点「复制地址」并粘贴到本机浏览器。 |

VPS 回环端口默认为 8765，遇到占用会尝试附近端口，再由系统分配。重复安装和升级沿用已保存的端口。源码构建的单机 Docker 镜像已包含官方 CLI 和 SSH，构建时需要连接镜像仓库、Node.js 包源、Go 模块源、Debian 软件源和 Python 软件源。

### Docker Compose 构建退出 100

从源码根目录运行 `docker compose --progress=plain -f deploy/docker-compose.yml build`，先看第一条 `Err:` 或 `E:`。如果日志仍把 `apt-get`、`pip` 和 `useradd` 连在同一步，请确认使用的是包含 `deploy/container-apt.sh` 的新版完整源码。

- 构建先通过 HTTPS 访问 `deb.debian.org`，失败后切换到官方 HTTPS 备用源 `ftp.debian.org` 和 `security.debian.org`。两轮均失败时，最后一轮临时使用 `http://deb.debian.org`，仍按 `Signed-By` 指定的密钥校验 Release 签名。每轮失败后都会清空索引。安装成功后，常规源和安全更新源都会恢复到 `https://deb.debian.org`。
- 三轮都失败时，请检查构建容器的 DNS、上述域名的 HTTPS 出站（TCP 443）和构建代理设置。HTTP 回退仅用于安装 Debian 软件包，后续安装 Colab CLI 仍需能访问 Python 软件源。
- 遇到证书、签名或时间错误时，先核对宿主机时间、网络代理和受信任的 CA。保留证书与仓库签名校验。遇到 `No space left on device` 时，检查 Docker 数据目录的空间和 inode。
- 修复后重新执行原安装命令即可，无需删除数据卷。反馈问题时请提供脱敏后的首条错误和所在步骤，勿发送代理凭据或环境变量。

## 域名与证书

- **Caddy**。安装器可复用标准 Caddyfile。证书尚在签发时，核对 DNS、防火墙和 `sudo journalctl -u caddy -n 50`，然后重新运行绑定命令。
- **Nginx**。安装器可复用 Debian 或 Ubuntu 的标准 `nginx.service`，使用 Certbot 签发，再运行 `nginx -t` 并平滑重载。签发失败先看 `/var/log/letsencrypt/letsencrypt.log`。若提示续期定时器未启用，且本机没有其他 Certbot 续期任务，可运行 `sudo systemctl enable --now certbot.timer`。
- **共享站点或自定义反代**。用 `sudo ss -lntp` 核对 80/443 的监听者。若已有站点占用该域名，换用空闲域名，或在现有反代中添加独立站点。上游填写状态中显示的回环地址。独立容器中的反代需要通过可达的宿主机入口转发。若手工按 [colab-nexus-v2.service.template](colab-nexus-v2.service.template) 部署并接入本机反向代理，须在 `/opt/colab-nexus-v2/.env` 中显式设置 `COLAB_NEXUS_TRUST_PROXY_HEADERS=true` 与 `COLAB_NEXUS_TRUSTED_PROXIES=127.0.0.1,::1`（与 `install.sh` 对齐），避免外网来源地址塌缩为 `127.0.0.1`。

Nginx 签发或重载失败时，安装器会尝试撤回本次站点改动。用 `sudo nginx -t` 和 `sudo journalctl -u nginx -n 50` 定位问题。若续签时其他站点还有待发布的配置，先处理这些改动，再运行 `sudo colab-fleet --reload-certificate`。用 `sudo colab-fleet --status` 查看证书加载状态。

## 升级与数据位置

在「系统设置 → 常规与关于 → 软件更新」查看新版。官方 VPS 安装和 Windows x64 桌面版支持在面板内安装更新。

**从旧版首次跨越安全升级协议时，不要使用旧面板更新或原地旧菜单直接升级。** 旧脚本可能只恢复程序而不回滚数据库。请在已有 VPS 上重新执行项目首页的引导命令，核验目标正式版安装器后选择 4 升级；或从同一固定发行标签取得 install.sh 与 SHA256SUMS.txt，按可信发行摘要核验，并执行：

```bash
# 将 vX.Y.Z 替换为已核验的目标正式标签
sudo bash install.sh --upgrade --tag vX.Y.Z && sudo colab-fleet --status
```

只有确认已安装维护菜单包含 `# colab-fleet-upgrade-protocol: final-snapshot-v1` 后，才可继续使用 `sudo colab-fleet --upgrade` 或面板更新。新版在识别旧菜单且没有候选程序索引节点的最终快照凭据及安全升级验证锁时，会在打开数据库前停止，旧程序可继续运行。

托管 VPS 自动维护仅支持安装器默认 SQLite 路径。若曾通过 .env 或 systemd 自定义数据库路径、PostgreSQL 连接或启动方式，升级自动停止；请按实际生效配置独立备份、确认任务已停妥并手工升级，不要用遗留默认库代替真实业务库。

联网首装通常通过 GitHub API 查询正式版。如果 GitHub 明确返回限流，安装器会从同一仓库的官方发行页确认标签，再按该版本的清单校验下载文件。

重复执行联网升级时，菜单会核对目标正式版的 SHA-256 清单。已装程序、菜单和运行版本都匹配时，直接报告已是当前版，无需重新下载程序。

需要固定版本时，在 `--install` 或 `--upgrade` 后加上 `--tag` 和对应的发行标签。使用 `--assets-dir` 离线安装或升级时，须指定与附件一致的标签。

升级前会检查抢卡和训练任务，备份程序、配置及数据库。新版无法启动或未通过健康检查时，安装器会尝试恢复旧程序。v2.0.1 及更早的官方 VPS 安装使用已核验的新版脚本首次升级后，如尚未启用面板更新，需运行一次 `sudo colab-fleet --enable-panel-updates`。Windows 原生桌面更新会检查程序与数据分区可用空间，成功更新后保留最近 5 份带成功标记的升级备份；旧格式备份和失败现场不自动删除。Windows 也可退出程序再更换 EXE。替换外层 Windows 启动器不会自动升级已有 WSL2 面板，请在所选发行版内按 VPS 安全过渡方式升级。手工安装及容器部署沿用原有升级方式。

| 安装方式 | 数据位置 |
| --- | --- |
| VPS 安装器 | 数据位于 `/var/lib/colab-nexus-v2`，升级备份位于 `/var/backups/colab-nexus-v2`。菜单选 6 会保留，选 7 会清除。 |
| Windows 统一启动器 · 云卡 | 面板在所选 WSL2 发行版中运行，数据和升级备份的位置与 VPS 安装器相同。 |
| Windows 统一启动器 · 自有主机 | `%LOCALAPPDATA%\ColabNexus\data`。退出程序后可备份整个目录，包含 SQLite 数据及本机保险库文件。 |
| 单机 Compose | `nexus_data` 命名卷保存账号环境和面板数据。 |

已有管理员会话时，可在「系统设置 → 口令与会话」改密。忘记口令时，请在部署面板的机器上执行下面的恢复流程。

## 卸载与重新安装

在 SSH 终端运行 `sudo colab-fleet`，root 用户省略 `sudo`。如果已经卸载或旧版菜单还没有选项 7，请用[首页短命令](../README.md#安装到-vps)重新打开最新菜单。

| 选项 | 用途 | 处理范围 |
| --- | --- | --- |
| 6 · 卸载程序 | 以后恢复原面板 | 移除服务、程序及本站域名和公网 IP 入口，保留数据库、账号、服务用户和升级备份。再次选 1 恢复。 |
| 7 · 彻底卸载 | 从零重新安装 | 额外清除本机数据库、管理员口令、账号授权、本地记录、升级备份和专用服务账号。无法撤销。 |

选 7 会先列出清理范围。只有在交互终端输入大写 `DELETE` 才会执行，直接回车取消。可用 `sudo colab-fleet --purge --dry-run` 预览，`sudo colab-fleet --purge` 仍需交互确认。选 6 后也能重新运行首页短命令选 7。

卸载会先停面板，再停更新监听和执行服务。更新队列中已拒收的空目录会被清理。非空拒收目录会移到仅管理员可访问的 `/run/colab-fleet-update.rejected-*` 临时目录，按提示在重启前核对和备份。未知文件或可疑路径会中止清理。

**卸载不会替你释放 Google 云卡。** 有在线或未核实停费的云卡、进行中的抢卡、训练或部署任务时，彻底卸载会中止。请先在面板核对，若已普通卸载可先恢复面板。发现目录归属不明或有挂载点时请先检查路径。清理中断后可按提示重新进入菜单核对，切勿直接删除系统目录。

共享的 Nginx、Caddy、证书以及自行导出到外部的备份会保留。支持颜色的终端会突出危险操作，如需纯文本显示，可运行 `sudo env NO_COLOR=1 colab-fleet`。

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

在源码根目录执行。已验证环境包含 Go 1.26、Node.js 24、pnpm 11 和 Python 3.11 或更高版本。完整验收可用 `make verify` 或以下命令。

```bash
python -B -X utf8 scripts/verify-project.py
```

脚本依次安装锁定依赖、构建前端、检查类型、在临时目录核对 OpenAPI 和生成类型，再运行前端单元测试、发行工具回归、Go 静态检查和全量测试。任一步失败即停止。使用 `--browser` 运行 6 项浏览器核心回归，覆盖查询缓存、菜单与网关、跨标签会话、账号迁移、后台恢复和关键操作流程。`--browser-all` 运行全部浏览器脚本，`--race` 增加 Go 竞态检查，`--installer` 运行离线安装与发行检查。`--full` 同时启用后三项。浏览器测试需要事先安装 Python Playwright 和 Chromium。脚本不会覆盖已有契约或执行发布。

也可以按下面的步骤手工构建。

```bash
(cd web && pnpm install --frozen-lockfile --ignore-scripts --prefer-offline && pnpm run build)
go vet -tags "with_quic,with_utls" ./...
go test -count=1 -tags "with_quic,with_utls" ./...
mkdir -p bin
CGO_ENABLED=0 go build -tags "with_quic,with_utls" -trimpath -ldflags="-s -w" -o bin/colab-nexus ./cmd/colab-nexus
./bin/colab-nexus serve
```

接口变更后先运行 `go run -tags "with_quic,with_utls" ./cmd/colab-nexus openapi --out web/src/shared/api/openapi.json`，再到 `web` 目录执行 `pnpm run gen:api` 和 `pnpm run typecheck`。Go 测试依赖编译好的前端资源。

从标签源码打公开发行包时，请在 PowerShell 将 `$tag` 设为对应的正式发行标签，再运行 `pwsh -File scripts/build-release.ps1 -Version $tag -PublicRelease`。使用空的输出目录，建议用默认的 `dist`，或通过 `-OutputDir` 指定仓库外的新目录。仓库内的自定义目录会产生未跟踪文件，下次公开构建前请先移出发行产物。公开构建始终重新生成前端资源，禁止跳过。

需要拆开控制面、网关和后台任务时，先配置共享主密钥 `COLAB_NEXUS_MASTER_KEY`、数据库口令 `NEXUS_PG_PASSWORD` 和独立的缓存口令 `NEXUS_REDIS_PASSWORD`（请使用至少 32 位随机十六进制字符，以免影响连接地址解析），再使用[多实例 Compose 配置](docker-compose.scaled.yml)。

## 离线核验发行包与演练回滚

在受信的源码根目录使用 Python 3.11 或更高版本。把同一次统一启动器发行版的 10 个附件单独放在一个目录里，保留原文件名。验证日志请写在目录外。以下命令默认仅读取附件，失败时返回非零退出码。

```bash
python -I -B scripts/verify-release.py dist --version v2.2.12
```

脚本核对完整清单、SHA-256、3 个程序的平台架构、Windows 图形子系统和内嵌版本标记，以及 3 个 ZIP。Windows 压缩包内只有一个启动器 EXE，程序、许可、声明和使用说明必须与单独附件或源码一致。v2.2.11 及以前的双入口包仍可用于旧版升级回滚验证。项目源码要符合公开导出规则，目录名、提交编号和数据库迁移编号也会检查。

- 加 `--compare download`，逐件比对另一个完整目录，例如重新下载的公开附件。
- 加 `--repo ../colab-fleet`，根据源码 ZIP 记录的提交号，与受信的本地公开仓库逐文件比对。可以再加 `--commit` 指定预期的 40 位提交号。脚本不会下载缺失的 Git 对象。
- 加 `--sha256` 核对清单本身的 SHA-256。请从可信构建记录或独立验证的发行记录获取摘要。附件和随包清单能一起被替换，仅凭二者相符无法确认来源。

### 在本机验证启动、升级和回滚

仅对已确认来源且信任的程序使用 `--smoke`。下面的 PowerShell 示例用两份受信构建目录取得清单摘要，对另外两份回下载目录执行演练。版本号和路径按实际情况替换。

```powershell
$newHash = (Get-FileHash -Algorithm SHA256 -LiteralPath ./dist/SHA256SUMS.txt).Hash
$oldHash = (Get-FileHash -Algorithm SHA256 -LiteralPath ./previous-dist/SHA256SUMS.txt).Hash
python -I -B scripts/verify-release.py ./download --version v2.2.12 --compare ./dist --smoke --sha256 $newHash --previous ./previous-download --previous-version v2.2.11 --previous-sha256 $oldHash
```

只测候选版空库启动时，省去三个 `--previous` 开头的参数。支持 Windows x64、Linux amd64 和 Linux arm64，Linux 使用普通用户。脚本复制并再次校验当前平台的面板程序，在临时目录以演练模式启动，只监听本机回环地址的临时端口。每次启动检查健康、就绪、首页、实际版本以及 SQLite 完整性和迁移编号。

升级演练先用原版创建空库，加入一条验收标记并备份，再让候选版打开原库。即使候选版启动失败，也会尝试从升级前快照恢复到新目录，重新启动原版并核对标记。临时目录自动清理。演练不安装系统服务，不启动云卡安装器，不使用现有业务库。进程仍具备当前用户的权限，这种隔离不能替代操作系统沙箱。

运行 `python -I -B scripts/test-verify-release.py` 可用合成附件和临时数据库复测校验与回滚流程，测试不会启动发行程序。

### 容器资源预算

Compose 默认限制每个面板容器为 2 GiB 内存、2 CPU，可设置 `NEXUS_PANEL_MEMORY_LIMIT` 和 `NEXUS_PANEL_CPU_LIMIT` 调整。多实例 PostgreSQL、Redis 和 Caddy 同样可通过 `NEXUS_PG_MEMORY_LIMIT` / `NEXUS_PG_CPU_LIMIT`、`NEXUS_REDIS_MEMORY_LIMIT` / `NEXUS_REDIS_CPU_LIMIT`、`NEXUS_PROXY_MEMORY_LIMIT` / `NEXUS_PROXY_CPU_LIMIT` 独立配置（默认分别为 1 GiB／2 CPU、768 MiB／1 CPU、256 MiB／1 CPU）。部署前按副本数量与实际宿主机资源核算，Redis 内存上限请为 256 MB 缓存、持久化和进程开销预留余量。调整上限后重新验证就绪与压力测试。

多实例模式下，控制面（`control`）和后台任务机（`worker`）共用 `nexus_data` 挂载到 `/app/data`，并保持一致的 Google OAuth 与官方 CLI 环境变量配置。首次从未挂载卷的旧版升级时，先备份原容器对应目录，在恢复到持久卷并确认文件权限前保留旧容器。已有数据库请沿用实际口令，新配置不会重置数据库。缓存设为 256 MB 上限，内存不足时拒绝新增写入，不会为腾空间提前淘汰分布式锁。

多实例 Compose 默认网桥为 `172.28.0.0/24`，宿主机网关为 `172.28.0.1`，`gateway-proxy` 固定网桥地址为 `172.28.0.250`（可用 `NEXUS_GATEWAY_PROXY_IP` 调整）。宿主机外层反向代理经 `127.0.0.1:18765` / `127.0.0.1:18766` 分别转发到 `control` 与 `gateway-proxy` 时，`control` 与 [gateway.Caddyfile](gateway.Caddyfile) 默认仅信任精确单地址 `172.28.0.1/32`（`NEXUS_FRONT_PROXY`），`gateway` 仅信任 `gateway-proxy` 单地址 `172.28.0.250/32`，避免同网桥其他容器伪造转发头或误剥企业私网客户端地址。修改网段或将外层代理移到其他容器后，用 `docker network inspect <Compose网络名>` 核对实际来源，并同步调整 `NEXUS_BRIDGE_SUBNET`、`NEXUS_BRIDGE_GATEWAY`、`NEXUS_FRONT_PROXY` 与 `NEXUS_GATEWAY_PROXY_IP`。勿信任整个私网。
