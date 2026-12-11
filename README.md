# 星穹算力台二代 · Colab Fleet

用中文网页面板管理 Colab 账号、云端显卡和自有主机，部署模型，查看训练进度、请求记录与算力账单。Go 程序内嵌 Vue 面板，单机使用 SQLite。

## 第一次安装选哪种方式

| 你要做什么 | 从哪里开始 |
| --- | --- |
| 绑定 Google 账号，使用 Colab 云端显卡 | 在 Debian 或 Ubuntu VPS 上按下节安装。Windows 用户也可以在启用了 systemd 的 WSL2 Ubuntu 终端执行同一套步骤。 |
| 在 Windows 本机运行面板、管理自有显卡主机 | 下载并完整解压下方的 Windows ZIP。 |
| 已有 Docker，准备从本仓库源码构建 | 使用下方的单机 Compose 命令。 |

新装面板使用**真实模式**。安装和设置管理员口令不会申请显卡。登录后可从总览接入第一个 Google 账号，已有自有显卡服务器的用户可以直接进入「显卡池」。

## 安装到 VPS

在使用 systemd 的 Debian 或 Ubuntu 上执行，支持 x86-64 和 ARM64。以下命令用于**全新安装**，同时安装官方 Colab CLI。已经安装过的用户请使用下方「从旧版升级」。以 root 登录时可以省略 `sudo`。

```bash
curl -fL --retry 3 https://github.com/yys9253462-gif/colab-fleet/releases/download/v2.1.6/install.sh -o colab-fleet-install.sh && sudo bash colab-fleet-install.sh --install --tag v2.1.6
```

1. 安装完成后运行 `sudo colab-fleet --status`，看到「本地服务就绪」并记下实际端口。默认从 8765 开始，遇到占用会自动避让。面板只监听服务器的回环地址。
2. 从自己的电脑访问 VPS 时，在本机终端执行安装结果里的 SSH 转发命令，填入平时登录 VPS 的用户名和地址，保持终端打开，再访问输出的网址。装在 WSL2 时，在同一台 Windows 电脑的浏览器打开 `http://localhost:实际端口`。要让其他设备直接通过域名访问，请按下一节绑定 HTTPS。
3. 在浏览器中设置管理员口令。总览中选择「去接入账号」，按提示完成 Google 授权。回到「账号」点击「同步」查看余额。

### 安装卡住时

| 终端或浏览器提示 | 处理方法 |
| --- | --- |
| 找不到 `curl`，或下载脚本失败 | Debian / Ubuntu 可先执行 `sudo apt-get update && sudo apt-get install -y curl ca-certificates`，再运行安装命令。下载失败时检查 VPS 到 GitHub 的网络。 |
| 不支持当前系统或 systemd 未启动 | 在目标 Linux 终端执行 `ps -p 1 -o comm=`，应显示 `systemd`。WSL2 用户可先启用 systemd 并重启 WSL，再执行安装。 |
| 面板已就绪，浏览器却打不开 | 先查 `sudo colab-fleet --status`。SSH 转发需要在自己的电脑上运行。如果本机 8765 已占用，可用 `ssh -N -L 18765:127.0.0.1:服务端口 用户@VPS地址`，再打开 `http://127.0.0.1:18765`。 |
| 官方 Colab CLI 安装失败或账号页提示找不到 CLI | 检查服务器能访问 Python 软件源，再运行 `sudo colab-fleet --install-cli`。已装好的面板可继续使用。 |
| 服务未就绪或发行文件校验失败 | 服务报错可用 `sudo journalctl -u colab-nexus-v2 -n 50 --no-pager` 查看原因。校验失败时重新下载同一版本的附件与校验清单。 |

### 绑定域名与 HTTPS

将域名的 A 记录及已有的 AAAA 记录指向本机，确认公网能访问 TCP 80 和 443。首次绑定时在安装终端设置管理员口令。已经通过 SSH 转发初始化的用户可以直接运行以下命令，把示例域名换成自己的域名。

```bash
sudo colab-fleet --bind-domain panel.example.com
```

- **已有 Nginx**。安装器可复用 Debian/Ubuntu 标准的 `nginx.service`，在已加载的站点目录添加单独的域名配置。它先验证 HTTP 验证文件能由新域名读取，再由 Certbot 签发证书。配置经 `nginx -t` 检查后平滑重载，最后使用该域名校验证书和面板就绪接口。若安装器提示续期定时器未启用，且本机没有其他 Certbot 续期任务，可运行 `sudo systemctl enable --now certbot.timer`。
- **已有 Caddy 或 80/443 空闲**。安装器可复用标准 Caddyfile，需要时会安装 Caddy。Caddy 负责签发和续期。如果首次校验时仍在签发，先核对域名解析、防火墙和 `sudo journalctl -u caddy -n 50`，然后重跑绑定命令。
- **共享网站或自定义入口**。如果目标域名已被其他站点或通配域名使用、Nginx 有待加载的修改、使用容器反代或无法确认 80/443 的归属，先运行 `sudo ss -lntp` 和 `sudo colab-fleet --status` 查监听地址。可以换用空闲域名，或在现有反代中为面板添加独立站点，将上游设为状态中显示的 `http://127.0.0.1:端口`。反代位于独立容器时，应通过可访问面板回环端口的宿主机入口转发。
- **Nginx 签发或重载失败**。安装器会尝试撤回本次站点改动。签发失败可查 `/var/log/letsencrypt/letsencrypt.log`，确认每条 A/AAAA 记录和公网 80 均可用于域名验证。重载失败可运行 `sudo nginx -t` 和 `sudo journalctl -u nginx -n 50`。若自动恢复失败，终端会给出原配置副本的位置。修复后再运行绑定命令。在此期间仍可通过 SSH 转发使用本地面板。

续签时如果其他网站有待发布的配置，安装器会保留已签发的新证，原网站继续使用当前已加载的配置。撤回草稿后执行 `sudo colab-fleet --reload-certificate`，即可加载已签发的新证。若这些改动也要上线，先审阅并运行 `sudo nginx -t && sudo systemctl reload nginx`，再用绑定域名命令更新安装器记录。`sudo colab-fleet --status` 可检查证书是否仍待加载。

### 在面板中检查更新

自 v2.1.0 起，面板每 6 小时检查一次本项目的 GitHub 正式发行版。登录后，发现新版时顶栏会出现「有更新」。点击提示或打开「系统设置 → 常规与关于 → 软件更新」，可以手动检查、按版本查看更新说明，再选择并确认安装。短暂离线时仍可查看上次成功取得的说明。

- 官方 VPS 安装和 Windows x64 桌面版支持点击升级。安装前会检查抢卡和训练任务，保存程序、数据库备份并验证新服务；若新版启动失败，会尝试恢复原程序。Windows 需要以普通用户身份启动桌面版，并对程序所在目录有写权限。
- 当前使用 v2.0.1 或更早版本时，先使用下面的命令或新的 Windows 程序升级到 v2.1.6。官方 VPS 升级后运行一次 `sudo colab-fleet --enable-panel-updates`；Windows 退出旧版本，换用新的桌面程序。之后发布的新版即可在面板内安装。
- 手工部署、容器与多实例部署也能查看发行说明，安装请沿用各自的部署流程。

### 从旧版升级

已使用菜单安装的 VPS 可直接升级到 v2.1.6。本版将全新安装统一为真实模式，联网首装默认包含官方 Colab CLI。已有实例升级时沿用原来的模式和数据。「在线模型」新增文本模型的生成速度和提示词处理速度。

```bash
sudo colab-fleet --upgrade --tag v2.1.6 && sudo colab-fleet --status
```

升级会检查进行中的抢卡和训练任务，遇到任务会退出，等任务结束后重试。升级前会备份旧程序、配置和数据库到 `/var/backups/colab-nexus-v2`。新版启动或健康检查失败时，安装器会尝试恢复原程序，并报告恢复结果和备份路径。

## 下载 Windows 版

Windows 10/11 x64 用户可直接下载并双击程序。首次启动在本机浏览器设置管理员口令。程序和网页已经打包，无需安装 Go、Node.js 或 Docker。[下载 Windows 程序](https://github.com/yys9253462-gif/colab-fleet/releases/download/v2.1.6/colab-nexus-v2-windows-amd64.exe) · [下载含中文说明的 ZIP](https://github.com/yys9253462-gif/colab-fleet/releases/download/v2.1.6/colab-nexus-v2-windows-amd64.zip)

Google 官方 Colab CLI 支持 Linux 和 macOS。在 Windows 上需要真实账号授权、申请云端显卡时，可在启用 systemd 的 WSL2 Ubuntu 中按 VPS 方式运行整套服务，或使用 Linux VPS。原生桌面版可在真实模式下管理自有显卡主机。[官方 CLI 系统要求](https://pypi.org/project/google-colab-cli/)

各平台的下载文件及 SHA-256 校验清单见[发行页](https://github.com/yys9253462-gif/colab-fleet/releases/tag/v2.1.6)。

### 日常维护

- VPS 安装后运行 `sudo colab-fleet` 可再次打开菜单，查看状态、安装官方 CLI、更换域名或升级。面板数据位于 `/var/lib/colab-nexus-v2`。卸载菜单保留数据，再次安装可继续使用。
- 仅通过 SSH 使用时，在自己的电脑执行 `ssh -N -L 8765:127.0.0.1:8765 用户@VPS地址`，再打开 `http://127.0.0.1:8765`。如果安装时选择了其他端口，将第二个 `8765` 换成面板的实际端口。
- Windows 数据默认存放在 `%LOCALAPPDATA%\ColabNexus\data`。升级时退出旧程序，解压新版或双击新的 EXE 即可继续使用。关闭程序后可备份整个数据目录，包含 SQLite 数据和本机保险库所需文件。

## 核心架构亮点

- **真正单文件零依赖交付**：编译期将前端静态构建包、数据库版本迁移脚本、声明式模型目录与远端推理运行包统一内嵌进单一原生可执行文件；免装运行环境、免装外置数据库、免装外部代理客户端。
- **一代数据无损平滑迁移**：内置 `migrate-v1` 迁移引擎，以只读方式解析一代 `nexus.db`（全量 `22` 张表）、`Fernet` 密文保险箱与隔离账号钥匙串，原子转加密为二代 `AES-256-GCM` 并保留原有管理员口令与网关密钥。
- **一码双模水平伸缩**：默认 `COLAB_NEXUS_ROLE=all`（全能单机）配内置单文件异步数据库与内存总线；高并发场景可通过进程角色拆分为 `control` / `gateway` / `worker`，无缝对接外部关系数据库与内存键值总线。
- **前后端强类型自动契约**：后端由 `Huma` 自动产出标准 `OpenAPI 3.1` 接口契约，前端构建期通过 `openapi-typescript` 自动生成强类型定义，彻底消除接口字段漂移。

## 当前功能概览

- 「账号」管理多个 Colab 账号的原生命令行授权、余额和批次，每个账号使用独立的 CLI 环境。点击账号卡片上的在线显卡数，可查看该账号的显卡。
- 「显卡池」管理云端显卡和自有主机，提供保活、游离卡扫描和停卡清理。
- 多区域抢卡；扫描到的游离卡自动纳管；一键把显卡重置到干净状态。
- 54 款内置模型配方，按上游许可下载和部署。统一网关同时兼容 OpenAI 与 Anthropic 协议。
- 「我的音色」：用 3～30 秒录音克隆声音，支持 VoxCPM2、OmniVoice、Chatterbox。
- 「模型训练」：用 5～10 分钟录音训练专属音色，支持 VoxCPM2、OmniVoice、Qwen3-TTS 的官方训练方式。结果可保存到服务器或该账号的谷歌云盘。

架构、模型配方格式及迁移流程分别见[系统架构](docs/ARCHITECTURE_V2.md)、[添加模型](docs/ADD_MODEL_GUIDE.md)和[一代数据迁移](docs/MIGRATION_FROM_V1.md)。

## 在服务器本机恢复管理员口令

有当前口令和有效登录会话时，可在「系统设置 → 口令与会话」改密。忘记口令时，持有目标数据库运维权限的管理员可使用已部署的二代程序。以下 SQLite 路径请替换为该服务实际使用的绝对路径。

```bash
./colab-nexus reset-admin-password --check --db-path /srv/colab-nexus-v2/data/nexus_v2.db
```

核对数据库位置、初始化状态及待撤销会话数。用密码管理器生成并保存 12 至 128 个字符的随机口令。以下 Bash 命令隐藏输入，保留首尾空格，并将新口令通过标准输入交给恢复命令。

```bash
set +x
IFS= read -r -s -p '输入新的管理员口令：' nexus_recovery_password
printf '\n'
printf '%s\n' "$nexus_recovery_password" | ./colab-nexus reset-admin-password --password-stdin --db-path /srv/colab-nexus-v2/data/nexus_v2.db
unset nexus_recovery_password
```

也可通过进程环境明确指定绝对的 `COLAB_NEXUS_DB_PATH` 或 `COLAB_NEXUS_DATA_DIR`。PostgreSQL 使用服务原有的 `COLAB_NEXUS_DATABASE_URL` 环境配置，运行上述两个子命令时省略 `--db-path`。恢复命令只打开已有二代库，不运行迁移或后台任务。成功后用新口令在网页登录。所有原有效管理员会话和关联的未兑换流票据失效，已建立的实时连接按原生命周期结束。审计记录包含撤销数量，账号保险库和网关密钥不参与改密事务。

若登录页此前因反复输错口令进入限流，请按页面提示等待剩余冷却时间，再输入新口令。

## 添加 Google 账号

1. 在真实运行模式打开「账号」，点「原生命令行授权」，填写账号别名。面板会在服务器启动独立的官方 Colab CLI 授权环境。
2. 点「打开谷歌官方授权页」，选择要绑定的 Google 账号并同意授权。需要切换浏览器时，可用「复制授权链接」在另一窗口打开。
3. 将 Google 返回的一次性授权码粘回刚才的绑定窗口，点「提交授权码并完成绑定」。如果链接过期，在窗口内重新生成链接并使用新授权码。
4. 绑定完成后，在账号卡片点「同步」核对官方计算单元余额。点在线显卡数量可进入该账号的显卡池。

存量账号卡片若显示「重新授权」，从该卡片发起更新。使用本站 Web OAuth 的存量账号需要保留原客户端的 ID、Secret 和已登记的完整回调地址。

## 使用 Docker Compose 安装

```bash
# 单机安装。在源码根目录执行，首次构建需要连接镜像仓库、Go 模块源及 Python 软件源。
docker compose -f deploy/docker-compose.yml up -d --build
docker compose -f deploy/docker-compose.yml ps
```

单机 Compose 启动后，在 Docker 主机打开 `http://127.0.0.1:8765` 完成首次设密。远程主机使用上文的 SSH 转发。源码构建的镜像内包含官方 Colab CLI 与 SSH 客户端；账号环境和面板数据保存在 `nexus_data` 命名卷中。

需要将控制面、网关和后台任务分开运行时，先为集群配置共享主密钥 `COLAB_NEXUS_MASTER_KEY` 和数据库口令 `NEXUS_PG_PASSWORD`，再使用 [多实例 Compose 配置](deploy/docker-compose.scaled.yml)。

## 常用开发与构建指令

```bash
# 1. 导出后端接口契约并生成前端强类型（默认启用 QUIC/uTLS 全协议代理核）
go run -tags "with_quic,with_utls" ./cmd/colab-nexus openapi --out web/src/shared/api/openapi.json
(cd web && pnpm install --frozen-lockfile && pnpm run gen:api && pnpm run build)

# 完整后端测试会校验内嵌首页，请在上述前端构建之后运行
go test -count=1 -tags "with_quic,with_utls" ./...

# 2. 编译零外部依赖单二进制程序（内嵌最新前端、54 款声明式模型目录与迁移脚本）
mkdir -p bin
CGO_ENABLED=0 go build -tags "with_quic,with_utls" -trimpath -ldflags="-s -w" -o bin/colab-nexus ./cmd/colab-nexus

# 3. 零写盘干跑与正式执行一代数据无损迁移（--dry-run 绝不创建目标库或主密钥）
./bin/colab-nexus migrate-v1 --from /path/to/colab-nexus/data --dry-run
./bin/colab-nexus migrate-v1 --from /path/to/colab-nexus/data

# 4. 只读健康体检与总帮助
./bin/colab-nexus doctor
./bin/colab-nexus --help

# 5. 启动服务（默认监听 127.0.0.1:8765）
./bin/colab-nexus serve
```

## 许可证与第三方组件

要从标签源码构建与发行页同名的附件，可在 Windows 安装 Go 1.26.10、Node.js 24、pnpm 11.25 和 Python 3.11 或更高版本，再从仓库根目录运行：

```powershell
cd web
pnpm install --frozen-lockfile --ignore-scripts --prefer-offline
pnpm run build
cd ..
go vet -tags "with_quic,with_utls" ./...
go test -count=1 -tags "with_quic,with_utls" ./...
pwsh -File scripts/build-release.ps1 -Version v2.1.6 -PublicRelease -SkipWeb -SkipOpenAPI
```

Colab Fleet 在 GPL-3.0-or-later 下发布。发行页提供与程序对应的源码、第三方组件源码和许可声明。程序内嵌 sing-box 代理组件，界面使用 Vue 和 Lucide 图标。模型目录列出各模型的上游地址和许可，模型权重在部署时下载。本项目独立维护，与 Google Colab 无隶属关系。[项目许可证](LICENSE) · [第三方声明](https://github.com/yys9253462-gif/colab-fleet/releases/download/v2.1.6/THIRD-PARTY-NOTICES.txt)
