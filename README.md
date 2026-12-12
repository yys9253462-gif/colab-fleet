# 星穹算力台二代 · Colab Fleet

用中文面板管理 Colab 账号和自有显卡主机，从 54 款内置配方部署模型，通过兼容 OpenAI 和 Anthropic 的网关调用。面板也支持语音克隆、模型训练和算力账单。

新安装默认使用**真实模式**。安装面板和设置口令不会申请显卡。[最新正式版发行说明与下载](https://github.com/yys9253462-gif/colab-fleet/releases/latest)

## 下载 Windows 版

**使用 Colab 云卡**（Windows 10/11 x64）　[下载 Windows 图形云卡安装器](https://github.com/yys9253462-gif/colab-fleet/releases/latest/download/colab-nexus-v2-windows-wsl2-amd64.exe)

双击下载的 EXE，在窗口点「开始安装或打开」。安装器会先查找已安装的面板，包括已停止的 WSL2 Ubuntu 或 Debian。第一次装面板时也会复用已有发行版，没有可用的个人发行版才下载 Ubuntu 24.04。首次安装面板会联网获取 GitHub 最新正式版，校验 SHA-256 后安装。「打开面板」可用后就可以设置口令，等窗口显示云卡面板已就绪，再到「账号」完成 Google 授权。今后双击同一个 EXE 即可重新打开。[云卡安装说明](deploy/windows/使用说明.txt)

**使用自己的 GPU 服务器**（Windows 10/11 x64）　[下载 Windows 桌面版](https://github.com/yys9253462-gif/colab-fleet/releases/latest/download/colab-nexus-v2-windows-amd64.exe)

双击 EXE，在打开的面板设置口令，到「显卡池」添加自己的主机。使用期间保持程序窗口打开。[下载含两种启动器和中文说明的 ZIP](https://github.com/yys9253462-gif/colab-fleet/releases/latest/download/colab-nexus-v2-windows-amd64.zip)

## 安装到 VPS

要使用 Colab 云端显卡，在启用 systemd 的 Debian 或 Ubuntu 上运行下面的命令。支持 x86-64 和 ARM64，联网首装会自动选择 GitHub 最新正式版，并安装官方 Colab CLI。Windows 用户也可以在启用了 systemd 的 WSL2 Ubuntu 终端中运行。已用 root 登录时，省略命令中的 `sudo`。

```bash
curl -fL --retry 3 https://github.com/yys9253462-gif/colab-fleet/releases/latest/download/install.sh -o colab-fleet-install.sh && sudo bash colab-fleet-install.sh --install
```

- 装在 **VPS** 时，在自己的电脑上执行安装器给出的 SSH 转发命令，保持终端打开，再访问提示的网址。默认端口是 8765，实际端口可用 `sudo colab-fleet --status` 查看。
- 装在 **WSL2** 时，在同一台 Windows 电脑打开 `http://localhost:8765`。若安装器分配了其他端口，使用它显示的网址。

## 使用 Docker Compose 安装

下载并解压源码，在包含 `deploy` 目录的项目根目录运行下面的命令。[下载最新正式版源码 ZIP](https://github.com/yys9253462-gif/colab-fleet/releases/latest/download/colab-fleet-source.zip)

```bash
docker compose -f deploy/docker-compose.yml up -d --build
```

在 Docker 主机打开 `http://127.0.0.1:8765`。装在远程服务器时，通过 [SSH 转发或 HTTPS](deploy/README.md#访问面板) 访问。

## 第一次打开面板

先设置管理员口令。使用 Colab 时，在总览点「去接入账号」，按提示完成 Google 授权，再到「账号」点「同步」查看余额。使用自己的 GPU 服务器时，直接到「显卡池」添加主机。接好显卡后，可到「模型配方」部署模型，并在「网关试验场」试用。

余额已同步为 0 CU 时，可在「多区域抢卡」选择「0 CU · 尝试 T4」，用一个空闲账号申请一次标准 T4。默认开启的「自动保活」会定期查看官方会话状态，可在申请前或获卡后关闭。Google 决定显卡分配、计费和空闲回收。

## 文档

- [安装排错、域名配置与升级](deploy/README.md) · [恢复管理员口令](deploy/README.md#恢复管理员口令)
- [添加模型配方](docs/ADD_MODEL_GUIDE.md) · [从一代迁移](docs/MIGRATION_FROM_V1.md) · [系统架构](docs/ARCHITECTURE_V2.md) · [从源码构建](deploy/README.md#从源码构建)

本项目独立维护，采用 GPL-3.0-or-later 许可证，与 Google Colab 无隶属关系。[许可证](LICENSE) · [第三方声明](https://github.com/yys9253462-gif/colab-fleet/releases/latest/download/THIRD-PARTY-NOTICES.txt)
