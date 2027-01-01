<div align="center">

# 星穹算力台二代 · Colab Fleet

**多账号混合算力调度 · 144 款全模态模型一键部署 · 兼容 OpenAI / Anthropic 智能网关**

[![最新正式版](https://img.shields.io/github/v/release/yys9253462-gif/colab-fleet?display_name=tag&color=2563eb&label=最新正式版)](https://github.com/yys9253462-gif/colab-fleet/releases/latest)
[![开源协议](https://img.shields.io/badge/许可证-GPL--3.0--or--later-16a34a)](LICENSE)
[![Go 版本](https://img.shields.io/badge/后端-Go%201.26%2B%20单二进制-00add8)](docs/ARCHITECTURE_V2.md)
[![前端栈](https://img.shields.io/badge/前端-Vue%203%20%2B%20TypeScript-42b883)](docs/ARCHITECTURE_V2.md)
[![支持平台](https://img.shields.io/badge/平台-Linux%20x64%2FARM64%20%7C%20Windows%20x64%20%7C%20Docker-475569)](#安装到-vps)

用中文面板统一纳管多 Google Colab 账号与自有显卡主机，从 **144 款内置配方**一键部署模型（涵盖 39 款大语言模型、38 款无审查模型、25 款图像、11 款视频、30 款语音与音乐及转写），并通过兼容 OpenAI 与 Anthropic 的统一网关调用。

[实拍预览](#控制台实拍预览) · [核心能力](#核心能力) · [下载 Windows 版](#下载-windows-版) · [安装到 VPS](#安装到-vps) · [Docker 部署](#使用-docker-compose-安装) · [最新正式版下载](https://github.com/yys9253462-gif/colab-fleet/releases/latest)

<br />

<img src="docs/screenshots/recipes-plaza.png" alt="星穹算力台二代 · 智能模型配方广场实拍" width="100%" />

</div>

> 新安装默认使用**真实模式**；安装面板与设置管理员口令不会自动申请显卡，也不会产生云端算力扣费。

---

## 核心能力

- **混合算力统一池化与防漏扣费**：同一面板纳管多 Colab 账号（支持 `G4-Blackwell 96GB`、`H100`、`A100`、`L4`、`T4`）与自有 Linux GPU 服务器；实时监测显存占用、算力负载、核心温度、系统内存与磁盘余量，支持多区域并发抢卡、空闲自动销卡、定时保活以及云端未定位实例全自动核对。
- **144 款内置配方与智能选型广场**：覆盖通用对话、无审查推理、生图、视频与语音/转写/音乐 5 大赛道，内置结构化选型导购、智能选型决策台与三枚快筛（首推旗舰 / 真机实测 / 商用友好），部署前自动核算显存安全红线、磁盘空间与显卡架构兼容。
- **多推理引擎统一编排**：集成 `vLLM`、`llama.cpp`（含 Qwen4 Unsloth Dynamic v3.5 + 内置 MTP）、`Strata v0.2.47`（全六大家族含 `q4_lite` 异构流式推理，让单张 L4 24GB 也能零换页跑 6/8-bit Qwen4 与千亿专家模型）、`Basalt v0.12.0`（Blackwell G4 专属单文件 NVFP4/MXFP8 + 内置 DFlash 2 引擎）、`ComfyUI`、`Diffusers` 与 `vLLM-Omni / SGLang-Omni`，自动下发最优化量化档位、加速内核与卸载策略。
- **首尾帧图生视频与同卡中文自动改写**：`MiniMax-H3`（首尾双帧 `FL2VA`）、`Wan2.2 TI2V-5B`、`LTX-Video 2B/13B`、`LTX-2.5 FP8` 五款视频模型**零额外下载**直通参考图生视频；`MiniMax-H3` 原生复用自带 `Qwen3-VL` 同卡原地将中文提示词改写为三段式英文脚本（零额外显卡、零额外权重下载）。
- **企业级统一接口网关**：兼容 OpenAI 与 Anthropic 协议，默认 `cache_aware` 缓存亲和智能路由，支持多卡自动溢出、故障切换、长任务异步渲染队列与服务端事件推送（SSE）、多密钥分模型鉴权及严格内联媒体安全校验。
- **全流程运维与双主题工作台**：内置网关试验场、语音克隆、模型微调训练、远端文件工作台、实时日志终端与算力账单对账；浅色/深色双主题适配桌面端与移动端。

---

## 控制台实拍预览

> 以下截图均实拍自 `v2.2.87` 真实运行环境（无演示假数据，已隐藏隐私信息）。点击图片可查看高清原图。

<table>
  <tr>
    <td width="50%" align="center">
      <img src="docs/screenshots/recipes-plaza.png" alt="智能模型配方广场（浅色主题）" /><br />
      <sub><b>智能模型配方广场（浅色）</b> · 144 款模型导购、决策台与三枚快筛</sub>
    </td>
    <td width="50%" align="center">
      <img src="docs/screenshots/recipes-dark.png" alt="智能模型配方广场（深色主题）" /><br />
      <sub><b>智能模型配方广场（深色）</b> · 低眩光深色主题与高对比徽标</sub>
    </td>
  </tr>
  <tr>
    <td width="50%" align="center">
      <img src="docs/screenshots/gpu-pool.png" alt="显卡池混合算力实时监控" /><br />
      <sub><b>显卡池监控</b> · 实时显存、算力负载、核心温度、磁盘与自动销卡倒计时</sub>
    </td>
    <td width="50%" align="center">
      <img src="docs/screenshots/racer.png" alt="多区域并发抢卡与实时事件流" /><br />
      <sub><b>多区域并发抢卡</b> · 6 档显卡优先级、快捷场景与实时事件流终端</sub>
    </td>
  </tr>
</table>

<p align="center">
  <img src="docs/screenshots/playground-video-i2v.png" alt="网关试验场 · 视频首尾帧参考图与同卡中文自动改写" width="92%" /><br />
  <sub><b>网关试验场（视频生成）</b> · 首帧/尾帧参考图上传、模式自动识别与 MiniMax-H3 同卡中文自动改写</sub>
</p>

---

## 144 款内置配方一览

| 赛道 | 数量 | 核心推理后端 | 典型代表与特色能力 |
| --- | :---: | --- | --- |
| **大语言模型** | 39 款 | `vLLM` / `llama.cpp` / `Strata` / `Basalt` | L4 24GB Qwen4 Dynamic v3.5 + MTP、Strata 6/8-bit 与千亿流式、G4 96GB 原生 NVFP4 与 Basalt 单包 |
| **无审查模型** | 36 款 | `llama.cpp` / `vLLM` / `Strata` / `Basalt` | 涵盖整模型去审查（含 L4 Qwen4 Dynamic v3.5 / Strata 与 G4 Basalt）及底座 LoRA 开关 |
| **图像生成** | 25 款 | `ComfyUI` / `Diffusers` | L4 24GB 真机实测调优（FLUX.3 Klein、Z-Image Turbo、Ming-Image、Qwen-Image 等） |
| **视频生成** | 11 款 | `ComfyUI` / `Diffusers` | 5 款零额外下载图生视频（含 `MiniMax-H3` 首尾双帧 `FL2VA` 与同卡中文自动改写） |
| **语音·转写·音乐** | 30 款 | `vLLM-Omni` / `SGLang-Omni` / `Diffusers` | 流式低首包 TTS、声音克隆、高并发共卡 ASR 与全精度音乐生成 |

---

## 系统架构

```mermaid
flowchart LR
  C["客户端 / SDK / 浏览器试验场"] --> GW["统一接口网关\nOpenAI & Anthropic · 缓存亲和路由 · 异步队列"]
  GW --> POOL["混合算力池\n多区域并发抢卡 Colab 云卡 + 自有 GPU 主机"]
  POOL --> ENG["多模态推理引擎\nvLLM · llama.cpp · Strata · Basalt · ComfyUI · Diffusers · Omni"]
  GW --> OBS["运维与可观测\n算力账单 · 远端工作台 · 模型训练 · 自动保活与核对"]
```

---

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
