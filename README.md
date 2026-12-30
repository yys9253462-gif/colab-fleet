# 星穹算力台二代 · Colab Fleet

用中文面板管理 Colab 账号和自有显卡主机，从 136 款内置配方部署模型（涵盖大语言模型、无审查模型、25 款图像、11 款视频、30 款语音与音乐及转写），通过兼容 OpenAI 和 Anthropic 的网关调用（默认采用 `cache_aware` 缓存亲和智能路由，支持多卡自动溢出与故障切换）。面板也支持语音克隆、模型训练和算力账单。

新安装默认使用**真实模式**。安装面板和设置口令不会申请显卡。[最新正式版发行说明与下载](https://github.com/yys9253462-gif/colab-fleet/releases/latest)

## 下载 Windows 版

[下载 Windows 统一启动器（x64）](https://github.com/yys9253462-gif/colab-fleet/releases/latest/download/colab-nexus-v2-windows-amd64.exe)　[含中文说明的 ZIP](https://github.com/yys9253462-gif/colab-fleet/releases/latest/download/colab-nexus-v2-windows-amd64.zip)

双击 EXE，启动器会查找原来的 WSL2 云卡面板，补齐所需组件并自动打开浏览器。已有可用的 Ubuntu 或 Debian 会优先复用。首次安装时，Windows 可能要求管理员授权或重启。重启后再次双击同一个 EXE 即可继续。

首次使用请在浏览器设置管理员口令。等窗口显示「云卡面板已就绪」，再到「账号」完成 Google 授权。使用期间请保留启动器窗口，可以最小化。原来只用 Windows 管理自有服务器的用户，可在同一窗口点「自有主机面板」打开原有数据。[查看使用说明](deploy/windows/使用说明.txt)

## 安装到 VPS

用 SSH 登录 Debian 或 Ubuntu 服务器，复制这一行，回车打开**中文安装菜单**。root 和有 sudo 权限的用户都用这条命令。

```bash
curl -fsSL https://github.com/yys9253462-gif/colab-fleet/raw/main/i | bash
```

首次安装选 **1**，自动获取最新正式版。需要 Google 云卡时，看到安装官方 Colab CLI 的提示直接回车即可。

- **有域名**时，先把域名解析到服务器，放行 TCP 80 和 443。绑定时输入 `y`，填域名并按提示设置管理员口令，安装器会自动申请 HTTPS 证书。
- **没有域名**时，回车跳过域名绑定，确认公网 IPv4 和 HTTPS 端口（默认 `8443`）。同意订户协议后自动申请和续期 [Let's Encrypt IP 证书](deploy/README.md#公网-ip-访问)。验证优先用 TCP `80`，被占用时自动改用 `443`。请放行实际使用的验证端口。两个端口都被占用时，安装器会自动识别并复用能提供验证文件的网站或 Docker 挂载目录，无需填写路径或停站。已安装的用户升级后选 **9 → 1**。
- **只用 SSH 转发**时，跳过域名绑定，在公网 IP 访问提示输入 `n`。安装后，在自己的电脑上运行菜单给出的转发命令。

**已安装**时运行 `sudo colab-fleet`，选 **2** 绑定域名，选 **3** 查看状态，选 **8** 管理公网 IP。已有自签证书时选 **9** 换成正式证书，无需重新部署模型。旧菜单没有 **9** 时先选 **4** 升级。

卸载时选 **6** 保留数据，以后可以恢复。需要从零重装才选 **7**，会永久删除数据库、账号授权和本机升级备份。请先确认没有正在计费的云卡。[查看卸载范围与保护措施](deploy/README.md#卸载与重新安装)

支持已启用 systemd 的 x86-64 和 ARM64 系统。在 WSL2 Ubuntu 终端手动安装时，建议关闭公网 IP 访问，用本机浏览器打开菜单显示的回环地址。[查看引导脚本](i) · [安装排错](deploy/README.md)

## 使用 Docker Compose 安装

下载并解压源码，在包含 `deploy` 目录的项目根目录运行下面的命令。[下载最新正式版源码 ZIP](https://github.com/yys9253462-gif/colab-fleet/releases/latest/download/colab-fleet-source.zip)

```bash
docker compose -f deploy/docker-compose.yml up -d --build
```

构建时如遇 `exit code: 100`，请查看 [Compose 安装排错](deploy/README.md#docker-compose-构建退出-100)。

在 Docker 主机打开 `http://127.0.0.1:8765`。装在远程服务器时，通过 [SSH 转发或 HTTPS](deploy/README.md#访问面板) 访问。

## 第一次打开面板

安装时已设置管理员口令可直接登录，否则先按页面提示设置。使用 Colab 时，在总览点「去接入账号」，按提示完成 Google 授权，再到「账号」点「同步」查看余额。使用自己的 GPU 服务器时，直接到「显卡池」添加主机。接好显卡后，可到「模型配方」部署模型，并在「网关试验场」试用。

余额已同步为 0 CU 时，可在「多区域抢卡」选择「0 CU · 尝试 T4」，用一个空闲账号申请一次标准 T4。默认开启的「自动保活」会定期查看官方会话状态，可在申请前或获卡后关闭。Google 决定显卡分配、计费和空闲回收。

## 文档

- [安装排错、域名配置与升级](deploy/README.md) · [恢复管理员口令](deploy/README.md#恢复管理员口令)
- [添加模型配方](docs/ADD_MODEL_GUIDE.md) · [从一代迁移](docs/MIGRATION_FROM_V1.md) · [系统架构](docs/ARCHITECTURE_V2.md) · [从源码构建](deploy/README.md#从源码构建)

本项目独立维护，采用 GPL-3.0-or-later 许可证，与 Google Colab 无隶属关系。[许可证](LICENSE) · [第三方声明](https://github.com/yys9253462-gif/colab-fleet/releases/latest/download/THIRD-PARTY-NOTICES.txt)
