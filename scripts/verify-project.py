"""串行验收当前检出，不改契约文件，不上传或部署。

支持分层验收开关：
- 默认模式：保持快捷执行（前端构建/类型检查、接口契约与类型一致性、前端 JS 单测、
  发行守卫测试、Windows 离线启动器脚本、Go 静态检查与全包单测、Git 空白检查），
  并在结束时输出完整的分层覆盖度汇总（清晰列出已跑项与跳过原因，不再静默忽略）。
- --race：追加 Go 并发竞态检测（在具备可用 C 编译器时开启 CGO_ENABLED=1 -race；
  缺失 C 编译器时清晰告警并记为跳过，绝不误判为通过）。
- --installer：在 Linux 或已装可用 WSL 的环境下执行离线安装器与发行守卫回归。
- --browser：追加本机 Playwright 浏览器端到端核心快速组回归。
- --browser-all：自动发现并执行 web/tests 下全部 Playwright 浏览器端到端回归。
- --full：全量门禁模式（等价于同时开启 --race、--installer 与 --browser-all）。
"""
import argparse
from collections import defaultdict
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
WEB = ROOT / "web"
API = WEB / "src/shared/api"
DEPLOY_INSTALL = ROOT / "deploy/install"
DEPLOY_WINDOWS = ROOT / "deploy/windows"
TAGS = "with_quic,with_utls"

# 浏览器核心快速组：保留既有 5 项高价值链路，并纳入本轮新增的关键高危端到端场景。
BROWSER_CORE_SCRIPTS = (
    "query_scope",
    "layout_and_gateway",
    "session_tab_sync",
    "account_transfer",
    "background_resume",
    "r29_critical_flows",
)

# 浏览器测试目录中的公共夹具与辅助模块（非独立测试用例）。
BROWSER_HELPER_NAMES = {"browser_simulation"}

# 跨平台离线 Python 安装与发行守卫（Windows 与 Linux 均可直接运行）。
INSTALLER_PYTHON_CHECKS = (
    ("发行防线守卫", ("deploy/install/test-release-guards.py",)),
    ("宿主反代布局守卫", ("deploy/install/test-ip-nginx-layout.py", "install.sh")),
)

# 无需 root 容器与外部公网的离线 Shell 安装/运维回归清单。
INSTALLER_SHELL_CHECKS = (
    ("官方命令行离线恢复", ("deploy/install/test-cli-recovery.sh",), False),
    ("Windows WSL 客体离线回归", ("deploy/windows/test-wsl2-guest.sh",), False),
    ("安装器 Python 隔离与回滚守卫", ("deploy/install/test-python-isolation.sh",), False),
    ("Caddy 事务原子校验与回滚回归", ("deploy/install/test-caddy-transaction.sh",), False),
    ("公网地址管理状态回读", ("deploy/install/test-ip-admin.sh",), False),
    ("交互式运维菜单回归", ("deploy/install/test-vps-menu.sh",), False),
    ("升级忙碌任务门禁", ("deploy/install/test-upgrade-busy.sh",), False),
    ("公网证书宿主反代续期（宿主机反代分支）", ("deploy/install/test-ip-renewal.sh", "install.sh", "--nginx-only"), False),
    ("首次安装计划预演", ("deploy/install/test-first-install.sh",), False),
    ("菜单参数解析设计守卫", ("deploy/install/test-menu-design.sh",), False),
    ("发行版下载与校验回归", ("deploy/install/test-release-latest.sh",), False),
    ("损坏下载受控重试回归", ("deploy/install/test-release-retry.sh",), False),
    ("当前版本地升级回放", ("deploy/install/test-upgrade-current-release.sh",), False),
    ("升级数据库回滚与单元刷新", ("deploy/install/test-upgrade-rollback.sh",), False),
    ("彻底卸载安全边界回归", ("deploy/install/test-purge.sh",), True),
)

# 需一次性 systemd 容器、特制外部替身或专用二进制的环境受限安装脚本（汇总中显式说明）。
INSTALLER_ENVIRONMENT_ONLY = (
    "deploy/install/test-installer.sh（需一次性 systemd 容器与 root 权限）",
    "deploy/install/test-nginx-reuse.sh（需一次性 Debian/systemd 容器与 Pebble 测试证书服务）",
    "deploy/install/test-panel-updates.sh（需一次性 systemd 容器与双版本正式发行包）",
    "deploy/install/test-port-fallback.sh（需一次性 Podman/systemd 容器）",
    "deploy/install/test-ip-https.sh（需普通用户权限与对应平台 Linux 二进制）",
    "deploy/test-container-apt.py（需容器镜像构建与 apt 软件源环境）",
    "deploy/test-container-live.sh（需容器运行环境与构建完成的正式镜像）",
)

WINDOWS_OFFLINE_SCRIPTS = ("lifecycle", "reuse", "install", "bootstrap", "window")

# 需完整 Windows 发行 EXE/ZIP 的环境受限 Windows 测试脚本（汇总中显式披露）。
WINDOWS_ENVIRONMENT_ONLY = (
    "deploy/windows/test-first-install.py（需已内嵌前端的 Windows 桌面 EXE 发行演练）",
    "deploy/windows/test-cloud-gui.py（需已构建的 Windows 统一图形 EXE 与发布 ZIP）",
)


def run(title, *command, cwd=ROOT, env=None):
    print(f"开始 {title}", flush=True)
    started = time.monotonic()
    try:
        subprocess.run(command, cwd=cwd, env=env, check=True)
    except subprocess.CalledProcessError as exc:
        raise SystemExit(f"{title}失败，退出码 {exc.returncode}") from None
    elapsed = time.monotonic() - started
    print(f"通过 {title}，耗时 {elapsed:.1f} 秒", flush=True)
    return elapsed


def same(generated, tracked):
    # Git 在 Windows 上检出时可能转换行尾。
    if generated.read_bytes().replace(b"\r\n", b"\n") != tracked.read_bytes().replace(b"\r\n", b"\n"):
        raise SystemExit(f"{tracked.name} 与生成结果不一致，请按源码构建说明更新契约和类型后重新验收")


def discover_browser_scripts():
    """自动发现 web/tests 下全部独立 Python 浏览器端到端脚本（保持核心组优先、其余字典序）。"""
    found = {
        p.stem
        for p in (WEB / "tests").glob("*.py")
        if p.stem not in BROWSER_HELPER_NAMES and not p.stem.startswith("_")
    }
    ordered = [name for name in BROWSER_CORE_SCRIPTS if name in found]
    rest = sorted(found - set(ordered))
    return ordered + rest


def detect_c_compiler():
    """检测当前主机是否存在可实际执行的 C 编译器，避免在无 CGO 环境下误判竞态检测结果。"""
    candidates = []
    for raw in (os.environ.get("CC"),):
        if raw and raw.strip():
            candidates.append(raw.strip())
    try:
        proc = subprocess.run(
            ["go", "env", "CC"],
            cwd=ROOT,
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            timeout=10,
        )
        if proc.returncode == 0 and proc.stdout.strip():
            candidates.append(proc.stdout.strip())
    except (OSError, subprocess.SubprocessError):
        pass
    candidates.extend(["gcc", "clang", "cc"])

    seen = set()
    for raw in candidates:
        stripped = raw.strip()
        unquoted = stripped[1:-1] if len(stripped) >= 2 and stripped[0] == stripped[-1] and stripped[0] in ('"', "'") else stripped
        if Path(unquoted).is_file():
            exe = unquoted
        else:
            try:
                parts = shlex.split(stripped, posix=(os.name != "nt"))
            except ValueError:
                parts = [unquoted]
            if not parts:
                continue
            exe = parts[0].strip('"\'')
        resolved = shutil.which(exe) or (exe if Path(exe).is_file() else None)
        if not resolved or resolved in seen:
            continue
        seen.add(resolved)
        try:
            probe = subprocess.run(
                [resolved, "--version"],
                capture_output=True,
                timeout=10,
            )
            if probe.returncode == 0:
                return resolved
        except (OSError, subprocess.SubprocessError):
            continue
    return None


def _wsl_linux_distros(wsl):
    """列举已安装的 WSL 发行版并排除容器引擎专用发行版。"""
    try:
        proc = subprocess.run([wsl, "--list", "--quiet"], capture_output=True, timeout=10)
        if proc.returncode != 0:
            return []
        raw = proc.stdout
        if b"\x00" in raw:
            text = raw.decode("utf-16-le", errors="replace")
        else:
            text = raw.decode("utf-8", errors="replace")
        distros = []
        for line in text.splitlines():
            name = line.strip().lstrip("\ufeff")
            if not name:
                continue
            low = name.lower()
            if low.startswith(("docker-desktop", "rancher-desktop", "podman-machine")):
                continue
            distros.append(name)
        return distros
    except (OSError, subprocess.SubprocessError):
        return []


def detect_wsl_bash():
    """在 Windows 下探测已安装且可直接执行 bash 的可用 WSL 发行版（避开容器发行版与登录脚本污染）。"""
    if os.name != "nt":
        return None
    wsl = shutil.which("wsl")
    if not wsl:
        return None
    candidates = [None] + _wsl_linux_distros(wsl)
    for distro in candidates:
        base_cmd = [wsl] + (["-d", distro] if distro else [])
        try:
            probe = subprocess.run(
                [*base_cmd, "--cd", str(ROOT), "-e", "bash", "-c", "id -u && uname -m"],
                capture_output=True,
                timeout=15,
            )
            if probe.returncode != 0:
                continue
            lines = [ln.strip() for ln in probe.stdout.decode("utf-8", errors="replace").splitlines() if ln.strip()]
            if not lines or not lines[0].isdigit():
                continue
            is_root = lines[0] == "0"
            arch = lines[1] if len(lines) > 1 else "x86_64"
            return (wsl, distro, is_root, arch)
        except (OSError, subprocess.SubprocessError):
            continue
    return None


def run_go_test_with_summary(title, packages, *, race=False, env=None):
    """运行 go test -json，实时输出失败详情并精确统计通过/跳过用例，防止静默跳过被忽视。"""
    print(f"开始 {title}", flush=True)
    started = time.monotonic()
    cmd = ["go", "test", "-json", "-count=1", "-tags", TAGS]
    if race:
        # 实测 WSL 下开启 -race 时单包耗时可达 15 分钟以上，显式放宽超时避免击穿默认 10m 限制。
        cmd.extend(["-race", "-timeout", "25m"])
    cmd.extend(packages)

    proc = subprocess.Popen(
        cmd,
        cwd=ROOT,
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
    )
    assert proc.stdout is not None

    passed_tests = 0
    failed_tests = 0
    failed_builds = 0
    skipped_by_pkg = defaultdict(list)
    pkg_results = {}
    outputs = defaultdict(list)
    build_outputs = defaultdict(list)
    non_json_lines = []

    for raw_line in proc.stdout:
        line = raw_line.decode("utf-8", errors="replace").rstrip("\r\n")
        if not line.startswith("{"):
            if line:
                non_json_lines.append(line)
            continue
        try:
            ev = json.loads(line)
        except json.JSONDecodeError:
            non_json_lines.append(line)
            continue

        action = ev.get("Action")
        pkg = ev.get("Package", "")
        test_name = ev.get("Test", "")
        key = (pkg, test_name)

        if action == "build-output":
            imp = ev.get("ImportPath") or pkg or "<build>"
            text = ev.get("Output", "")
            if text:
                build_outputs[imp].append(text)
        elif action == "build-fail":
            imp = ev.get("ImportPath") or pkg or "<build>"
            failed_builds += 1
            print(f"[编译失败] {imp}", flush=True)
            for chunk in build_outputs.pop(imp, ()):
                sys.stdout.write(chunk)
            sys.stdout.flush()
        elif action == "output":
            text = ev.get("Output", "")
            if text:
                outputs[key].append(text)
        elif test_name:
            if action == "pass":
                passed_tests += 1
                outputs.pop(key, None)
            elif action == "skip":
                skipped_by_pkg[pkg].append(test_name)
                outputs.pop(key, None)
            elif action == "fail":
                failed_tests += 1
                print(f"[失败] {pkg} :: {test_name}", flush=True)
                for chunk in outputs.pop(key, ()):
                    sys.stdout.write(chunk)
                sys.stdout.flush()
        else:
            if action in ("pass", "fail", "skip"):
                pkg_results[pkg] = action
                if action == "fail":
                    failed_build_imp = ev.get("FailedBuild", "")
                    if failed_build_imp and failed_build_imp in build_outputs:
                        print(f"[编译失败] {failed_build_imp}", flush=True)
                        for chunk in build_outputs.pop(failed_build_imp, ()):
                            sys.stdout.write(chunk)
                    print(f"[包失败] {pkg}", flush=True)
                    for chunk in outputs.pop(key, ()):
                        sys.stdout.write(chunk)
                    sys.stdout.flush()
                else:
                    outputs.pop(key, None)

    rc = proc.wait()
    elapsed = time.monotonic() - started
    if rc != 0:
        for imp, chunks in build_outputs.items():
            print(f"[编译失败] {imp}", flush=True)
            for chunk in chunks:
                sys.stdout.write(chunk)
            sys.stdout.flush()
        for extra in non_json_lines[-40:]:
            print(extra, flush=True)
        raise SystemExit(
            f"{title}失败，退出码 {rc}（失败用例 {failed_tests} 条，编译失败 {failed_builds} 个包）"
        )

    total_skipped = sum(len(items) for items in skipped_by_pkg.values())
    pkg_count = len(pkg_results)
    print(
        f"通过 {title}，耗时 {elapsed:.1f} 秒（测试包 {pkg_count} 个，通过用例 {passed_tests} 条，条件跳过 {total_skipped} 条）",
        flush=True,
    )
    if total_skipped > 0:
        pkg_brief = "、".join(
            f"{pkg.split('/')[-1]}({len(names)})"
            for pkg, names in sorted(skipped_by_pkg.items())
        )
        print(f"  [提示] Go 条件跳过分布（依赖外部数据库/专用环境）：{pkg_brief}", flush=True)
    return {
        "packages": pkg_count,
        "passed": passed_tests,
        "skipped": total_skipped,
        "skipped_by_pkg": dict(skipped_by_pkg),
        "elapsed": elapsed,
    }


def _run_ip_renewal_binary_half(*, wsl_cmd=None, linux_arch="x86_64", is_root=False, ran=None, skipped=None):
    """执行 deploy/install/test-ip-renewal.sh 后半 286 行二进制热重载续期回归；不可执行时显式披露而非静默跳过。"""
    label = "deploy/install/test-ip-renewal.sh（二进制热重载续期 286 行）"
    if is_root:
        print(f"[告警] 跳过 {label}：该段回归要求普通用户运行", flush=True)
        skipped.append(f"{label}（root 身份跳过）")
        return
    if not shutil.which("go"):
        print(f"[告警] 跳过 {label}：缺少 Go 编译器无法生成临时 Linux 测试二进制", flush=True)
        skipped.append(f"{label}（缺少 Go 工具链）")
        return
    goarch = "arm64" if linux_arch in ("aarch64", "arm64") else "amd64"
    check_openssl = ([*wsl_cmd, "-e", "bash", "-c", "command -v openssl >/dev/null"] if wsl_cmd else ["bash", "-c", "command -v openssl >/dev/null"])
    try:
        if subprocess.run(check_openssl, capture_output=True, timeout=10).returncode != 0:
            print(f"[告警] 跳过 {label}：Linux/WSL 环境缺少 openssl", flush=True)
            skipped.append(f"{label}（缺少 openssl）")
            return
    except (OSError, subprocess.SubprocessError):
        print(f"[告警] 跳过 {label}：无法检测 openssl 环境", flush=True)
        skipped.append(f"{label}（环境探测失败）")
        return

    with tempfile.TemporaryDirectory(prefix="nexus-ip-renew-bin-") as tmp_dir:
        bin_path = Path(tmp_dir) / "panel-linux"
        build_env = dict(os.environ, CGO_ENABLED="0", GOOS="linux", GOARCH=goarch)
        run("编译 IP 证书续期临时 Linux 面板", "go", "build", "-trimpath", "-tags", TAGS, "-o", bin_path, "./cmd/colab-nexus", env=build_env)
        if wsl_cmd:
            conv = subprocess.run(
                [*wsl_cmd, "-e", "wslpath", "-a", "-u", str(bin_path)],
                capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=10,
            )
            if conv.returncode != 0 or not conv.stdout.strip():
                print(f"[告警] 跳过 {label}：wslpath 转换临时二进制路径失败", flush=True)
                skipped.append(f"{label}（wslpath 转换失败）")
                return
            guest_bin = conv.stdout.strip()
            run("安装器(WSL) 公网证书热重载续期（全量二进制 286 行）", *wsl_cmd, "--cd", str(ROOT), "-e", "bash", "deploy/install/test-ip-renewal.sh", "install.sh", guest_bin)
        else:
            run("安装器 公网证书热重载续期（全量二进制 286 行）", "bash", "deploy/install/test-ip-renewal.sh", "install.sh", str(bin_path))
        ran.append(label)


def run_installer_layer(summary, *, python_checks_done=False):
    """执行安装器与发行防线回归层（跨平台 Python 守卫 + Linux/WSL 离线 Shell 回归 + test-ip-renewal 全量二进制段）。"""
    ran = []
    skipped = []

    if python_checks_done:
        for _, args in INSTALLER_PYTHON_CHECKS:
            ran.append(args[0])
    else:
        for title, args in INSTALLER_PYTHON_CHECKS:
            run(f"安装发行 {title}", sys.executable, "-I", "-B", "-X", "utf8", *args)
            ran.append(args[0])

    if os.name != "nt":
        is_root = hasattr(os, "geteuid") and os.geteuid() == 0
        for title, args, forbid_root in INSTALLER_SHELL_CHECKS:
            if forbid_root and is_root:
                print(f"[告警] 跳过 {title}（{args[0]}）：当前以 root 身份运行，彻底卸载测试要求普通用户执行", flush=True)
                skipped.append(f"{args[0]}（root 身份跳过）")
                continue
            run(f"安装器 {title}", "bash", *args)
            ran.append(args[0])
        _run_ip_renewal_binary_half(linux_arch=os.uname().machine if hasattr(os, "uname") else "x86_64", is_root=is_root, ran=ran, skipped=skipped)
    else:
        wsl_info = detect_wsl_bash()
        if not wsl_info:
            print(
                "[告警] 已请求 --installer，但当前 Windows 主机未检测到可用 WSL/bash 发行版；"
                "已执行 2 项跨平台 Python 守卫，跳过全部 Shell 安装器脚本（含 test-ip-renewal.sh 二进制续期 286 行；请在 Linux 或已配置 WSL 环境下重跑）。",
                flush=True,
            )
            for _, args, _ in INSTALLER_SHELL_CHECKS:
                skipped.append(f"{args[0]}（未检测到可用 WSL/bash）")
            skipped.append("deploy/install/test-ip-renewal.sh（二进制热重载续期 286 行：未检测到可用 WSL/bash）")
        else:
            wsl_bin, wsl_distro, wsl_is_root, wsl_arch = wsl_info
            wsl_base = [wsl_bin] + (["-d", wsl_distro] if wsl_distro else [])
            for title, args, forbid_root in INSTALLER_SHELL_CHECKS:
                if forbid_root and wsl_is_root:
                    print(f"[告警] 跳过 {title}（{args[0]}）：WSL 默认用户为 root，彻底卸载测试要求普通用户执行", flush=True)
                    skipped.append(f"{args[0]}（WSL 默认用户为 root）")
                    continue
                run(f"安装器(WSL) {title}", *wsl_base, "--cd", str(ROOT), "-e", "bash", *args)
                ran.append(args[0])
            _run_ip_renewal_binary_half(wsl_cmd=wsl_base, linux_arch=wsl_arch, is_root=wsl_is_root, ran=ran, skipped=skipped)

    total_offline = len(INSTALLER_PYTHON_CHECKS) + len(INSTALLER_SHELL_CHECKS) + 1
    if skipped:
        summary.append((
            "安装与发行回归（--installer）",
            "部分跳过",
            f"已执行 {len(ran)}/{total_offline} 项离线阶段（含 test-ip-renewal 二进制 286 行），跳过 {len(skipped)} 项（另 {len(INSTALLER_ENVIRONMENT_ONLY)} 项需容器/专用环境）",
        ))
    else:
        summary.append((
            "安装与发行回归（--installer）",
            "已通过",
            f"已执行 {len(ran)}/{total_offline} 项离线阶段（含 test-ip-renewal 二进制 286 行；另 {len(INSTALLER_ENVIRONMENT_ONLY)} 项需容器/专用环境，未纳入本机离线跑）",
        ))


def print_coverage_summary(summary, total_elapsed):
    print("\n================ 分层验收覆盖度汇总 ================", flush=True)
    for layer, status, detail in summary:
        print(f"- [{status}] {layer}：{detail}", flush=True)
    print(f"总耗时：{total_elapsed:.1f} 秒（未执行提交、上传或部署）", flush=True)
    print("====================================================", flush=True)


def verify(browser=False, *, browser_all=False, race=False, installer=False):
    started_all = time.monotonic()
    pnpm = shutil.which("pnpm")
    if not pnpm or not shutil.which("go") or not shutil.which("node"):
        raise SystemExit("请先安装 Go、Node.js 和 pnpm")

    summary = []
    js_tests = sorted((WEB / "tests").glob("*.test.js"))
    all_browser_scripts = discover_browser_scripts()

    run("安装锁定依赖", pnpm, "install", "--frozen-lockfile", "--ignore-scripts", "--prefer-offline", cwd=WEB)
    # web/package.json 的 build 已串联 vue-tsc --noEmit && vite build，避免重复运行第二遍 vue-tsc。
    run("前端类型与生产构建", pnpm, "run", "build", cwd=WEB)
    summary.append(("前端构建与类型检查", "已通过", "依赖锁定安装 + vue-tsc 类型检查 + vite 生产构建"))

    with tempfile.TemporaryDirectory(prefix="nexus-verify-") as name:
        tmp = Path(name)
        run("导出契约", "go", "run", "-tags", TAGS, "./cmd/colab-nexus", "openapi",
            "--out", tmp / "openapi.json")
        same(tmp / "openapi.json", API / "openapi.json")
        run("生成前端类型", pnpm, "exec", "openapi-typescript", "src/shared/api/openapi.json",
            "-o", tmp / "schema.generated.ts", cwd=WEB)
        same(tmp / "schema.generated.ts", API / "schema.generated.ts")
        summary.append(("接口契约与前端类型", "已通过", "临时目录生成并逐字节对齐 openapi.json 与 schema.generated.ts"))

        run("前端单元测试", "node", "--test", *js_tests, cwd=WEB)
        summary.append(("前端 JS 单元与行为测试", "已通过", f"已执行 {len(js_tests)}/{len(js_tests)} 个测试文件"))

        run("发行校验器测试", sys.executable, "-I", "-B", "-X", "utf8", "scripts/test-verify-release.py")
        run("发行与安装边界测试", sys.executable, "-I", "-B", "-X", "utf8", "scripts/test-packaging-guards.py")
        for title, py_args in INSTALLER_PYTHON_CHECKS:
            run(f"跨平台安装守卫 {title}", sys.executable, "-I", "-B", "-X", "utf8", *py_args)
        summary.append(("发行与打包守卫", "已通过", "test-verify-release.py + test-packaging-guards.py + 2 项跨平台安装 Python 守卫"))

        if os.name == "nt":
            for script in WINDOWS_OFFLINE_SCRIPTS:
                run(f"Windows 离线安装 {script}", "powershell.exe", "-NoProfile", "-NonInteractive",
                    "-STA", "-ExecutionPolicy", "RemoteSigned", "-File", f"deploy/windows/test-wsl2-{script}.ps1")
            summary.append((
                "Windows 离线启动器脚本",
                "已通过",
                f"已执行 {len(WINDOWS_OFFLINE_SCRIPTS)}/{len(WINDOWS_OFFLINE_SCRIPTS)} 项 PowerShell 离线脚本（另 {len(WINDOWS_ENVIRONMENT_ONLY)} 项首装/图形入口核验脚本需发行包演练）",
            ))
        else:
            summary.append((
                "Windows 离线启动器脚本",
                "已跳过",
                f"0/{len(WINDOWS_OFFLINE_SCRIPTS)}（当前为非 Windows 平台，跳过 PowerShell 离线脚本）",
            ))

        run("Go 静态检查", "go", "vet", "-tags", TAGS, "./...")
        go_stats = run_go_test_with_summary("Go 全量测试", ("./...",))
        summary.append((
            "Go 静态检查与全包单测",
            "已通过",
            f"go vet 全过；单测 {go_stats['packages']} 包、通过 {go_stats['passed']} 条、条件跳过 {go_stats['skipped']} 条",
        ))

        if race:
            compiler = detect_c_compiler()
            if not compiler:
                print(
                    "[告警] 已请求 Go 并发竞态检测（--race），但当前主机未检测到可用的 C 编译器（gcc/clang/cc），"
                    "无法启用 CGO 竞态检测，已跳过（不记作通过；请在安装 MinGW/gcc 或在 Linux/测试机环境下运行 --race）。",
                    flush=True,
                )
                summary.append((
                    "Go 并发竞态检测（--race）",
                    "告警跳过",
                    "缺失可用 C 编译器（CGO 不可用），未执行竞态检测，未计入通过",
                ))
            else:
                race_env = dict(os.environ)
                race_env["CGO_ENABLED"] = "1"
                print(f"检测到可用 C 编译器：{compiler}，启用 CGO_ENABLED=1 执行竞态检测", flush=True)
                race_stats = run_go_test_with_summary(
                    "Go 并发竞态检测",
                    ("./internal/...", "./cmd/..."),
                    race=True,
                    env=race_env,
                )
                summary.append((
                    "Go 并发竞态检测（--race）",
                    "已通过",
                    f"CGO 竞态检测全过（{race_stats['packages']} 包、通过 {race_stats['passed']} 条、跳过 {race_stats['skipped']} 条）",
                ))
        else:
            summary.append(("Go 并发竞态检测（--race）", "未启用", "默认快捷模式未开启，可传 --race 或 --full 执行"))

        if installer:
            run_installer_layer(summary, python_checks_done=True)
        else:
            total_shell = len(INSTALLER_SHELL_CHECKS) + 1
            summary.append((
                "安装与发行回归（--installer）",
                "未启用",
                f"2 项跨平台 Python 守卫已随默认层执行；0/{total_shell} 项 Shell 回归阶段（含 test-ip-renewal 二进制 286 行；可传 --installer 或 --full 执行）",
            ))

        if browser or browser_all:
            selected_scripts = all_browser_scripts if browser_all else [
                name for name in BROWSER_CORE_SCRIPTS if (WEB / "tests" / f"{name}.py").is_file()
            ]
            binary = tmp / ("panel.exe" if os.name == "nt" else "panel")
            run("编译演练面板", "go", "build", "-trimpath", "-tags", TAGS, "-o", binary, "./cmd/colab-nexus")
            for idx, script in enumerate(selected_scripts, start=1):
                run(
                    f"浏览器 ({idx}/{len(selected_scripts)}) {script}",
                    sys.executable, "-B", "-X", "utf8", WEB / "tests" / f"{script}.py", binary, "-v",
                )
            if browser_all:
                summary.append((
                    "Playwright 浏览器端到端回归",
                    "已通过",
                    f"已执行全部 {len(selected_scripts)}/{len(all_browser_scripts)} 项浏览器回归脚本（--browser-all）",
                ))
            else:
                remaining = max(0, len(all_browser_scripts) - len(selected_scripts))
                summary.append((
                    "Playwright 浏览器端到端回归",
                    "部分覆盖",
                    f"已执行核心快速组 {len(selected_scripts)}/{len(all_browser_scripts)} 项（其余 {remaining} 项可通过 --browser-all 运行）",
                ))
        else:
            summary.append((
                "Playwright 浏览器端到端回归",
                "未启用",
                f"0/{len(all_browser_scripts)}（未传 --browser 核心组或 --browser-all 全量组；不再静默忽略）",
            ))

    if (ROOT / ".git").exists():
        run("未暂存改动检查", "git", "diff", "--check")
        run("暂存改动检查", "git", "diff", "--cached", "--check")
        summary.append(("Git 空白与行尾守卫", "已通过", "git diff --check 与 git diff --cached --check 零问题"))
    else:
        summary.append(("Git 空白与行尾守卫", "已跳过", "当前目录不含 .git 元数据"))

    print_coverage_summary(summary, time.monotonic() - started_all)


def parse_args(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--browser", action="store_true", help="追加本机 Playwright 核心快速组演练，需预先安装 Chromium")
    parser.add_argument("--browser-all", action="store_true", help="自动发现并执行 web/tests 下全部 Playwright 浏览器端到端回归")
    parser.add_argument("--race", action="store_true", help="追加 Go 并发竞态检测（需要可用 C 编译器与 CGO 支持，缺失时告警不误判）")
    parser.add_argument("--installer", action="store_true", help="在 Linux 或已装 WSL 环境下执行安装器与发行防线离线回归")
    parser.add_argument("--full", action="store_true", help="开启全量验收门禁（等价于 --race --installer --browser-all）")
    return parser.parse_args(argv)


if __name__ == "__main__":
    args = parse_args()
    verify(
        browser=args.browser or args.full,
        browser_all=args.browser_all or args.full,
        race=args.race or args.full,
        installer=args.installer or args.full,
    )
