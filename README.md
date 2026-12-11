# 星穹算力台二代 · Colab Fleet

用中文网页面板管理 Colab 账号、云端显卡和自有主机，部署模型，查看训练进度、请求记录与算力账单。Go 程序内嵌 Vue 面板，单机使用 SQLite。

## 安装到 VPS

在使用 systemd 的 Debian 或 Ubuntu VPS 上运行下面这行命令。支持 x86-64 和 ARM64。已登录 root 的用户可以省略 `sudo`。

```bash
curl -fL --retry 3 https://github.com/yys9253462-gif/colab-fleet/releases/download/v2.1.4/install.sh -o colab-fleet-install.sh && sudo bash colab-fleet-install.sh --tag v2.1.4
```

在中文菜单选「1 安装服务」。想先体验面板可选 `simulation` 演练模式。域名可以留空，安装器会打印 SSH 转发命令。面板始终监听 `127.0.0.1`。

首次安装默认从 8765 选端口，也可以填自己的首选端口。如果已被占用，安装器会顺次试用附近端口，最多检查 101 个，再由系统分配空闲端口。若在服务启动前被抢占，安装器最多尝试启动三次。用 `sudo colab-fleet --status` 可查到实际端口。重复安装和升级都沿用已保存的端口，以便原有 SSH 转发和反代继续使用。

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
- 当前使用 v2.0.1 或更早版本时，先使用下面的命令或新的 Windows 程序升级到 v2.1.4。官方 VPS 升级后运行一次 `sudo colab-fleet --enable-panel-updates`；Windows 退出旧版本，换用新的桌面程序。之后发布的新版即可在面板内安装。
- 手工部署、容器与多实例部署也能查看发行说明，安装请沿用各自的部署流程。

### 从旧版升级

已使用菜单安装的 VPS 可直接升级到 v2.1.4。打开抢卡任务日志，可以按账号和出口查看每次尝试的显卡、分配回执及换卡原因。中签后，日志也会列出该轮尚未尝试的卡型和出口。旧任务保留当时记录的日志。

```bash
sudo colab-fleet --upgrade --tag v2.1.4 && sudo colab-fleet --status
```

升级会检查进行中的抢卡和训练任务，遇到任务会退出，等任务结束后重试。升级前会备份旧程序、配置和数据库到 `/var/backups/colab-nexus-v2`。新版启动或健康检查失败时，安装器会尝试恢复原程序，并报告恢复结果和备份路径。

## 下载 Windows 版

Windows 10/11 x64 用户可直接下载并双击程序。首次启动在本机浏览器设置管理员口令。程序和网页已经打包，无需安装 Go、Node.js 或 Docker。[下载 Windows 程序](https://github.com/yys9253462-gif/colab-fleet/releases/download/v2.1.4/colab-nexus-v2-windows-amd64.exe) · [下载含中文说明的 ZIP](https://github.com/yys9253462-gif/colab-fleet/releases/download/v2.1.4/colab-nexus-v2-windows-amd64.zip)

Google 官方 Colab CLI 支持 Linux 和 macOS。在 Windows 上需要真实账号授权、申请云端显卡时，可在启用 systemd 的 WSL2 Ubuntu 中按 VPS 方式运行整套服务，或使用 Linux VPS。演练面板可以直接使用 Windows 版。[官方 CLI 系统要求](https://pypi.org/project/google-colab-cli/)

各平台的下载文件及 SHA-256 校验清单见[发行页](https://github.com/yys9253462-gif/colab-fleet/releases/tag/v2.1.4)。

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

存量账号卡片若显示「重新授权」，从该卡片发起更新。使用本站 Web OAuth 的存量账号需要保留原客户端的 ID、Secret 和已登记的完整回调地址。演练模式可通过「手动建档（演练）」测试账号页面。

## 快速启动（Docker 一键部署或源码单二进制）

```bash
# 方式一：Docker Compose 单机一键启动（零外置数据库，自动解决非 root 数据卷权限）
docker compose -f deploy/docker-compose.yml up -d --build

# 方式二：高并发双面分离集群（控制面 + 多副本推理网关 + 后台任务机 + PostgreSQL + Redis）
COLAB_NEXUS_MASTER_KEY="替换为随机强密钥" docker compose -f deploy/docker-compose.scaled.yml up -d --build
```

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
pwsh -File scripts/build-release.ps1 -Version v2.1.4 -PublicRelease -SkipWeb -SkipOpenAPI
```

Colab Fleet 在 GPL-3.0-or-later 下发布。发行页提供与程序对应的源码、第三方组件源码和许可声明。程序内嵌 sing-box 代理组件，界面使用 Vue 和 Lucide 图标。模型目录列出各模型的上游地址和许可，模型权重在部署时下载。本项目独立维护，与 Google Colab 无隶属关系。[项目许可证](LICENSE) · [第三方声明](https://github.com/yys9253462-gif/colab-fleet/releases/download/v2.1.4/THIRD-PARTY-NOTICES.txt)
