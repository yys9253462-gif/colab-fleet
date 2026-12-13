"""串行验收当前检出，不改契约文件，不上传或部署。"""
import argparse
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
WEB = ROOT / "web"
API = WEB / "src/shared/api"
TAGS = "with_quic,with_utls"


def run(title, *command, cwd=ROOT):
    print(f"开始 {title}", flush=True)
    started = time.monotonic()
    try:
        subprocess.run(command, cwd=cwd, check=True)
    except subprocess.CalledProcessError as exc:
        raise SystemExit(f"{title}失败，退出码 {exc.returncode}") from None
    print(f"通过 {title}，耗时 {time.monotonic() - started:.1f} 秒", flush=True)


def same(generated, tracked):
    # Git 在 Windows 上检出时可能转换行尾。
    if generated.read_bytes().replace(b"\r\n", b"\n") != tracked.read_bytes().replace(b"\r\n", b"\n"):
        raise SystemExit(f"{tracked.name} 与生成结果不一致，请按源码构建说明更新契约和类型后重新验收")


def verify(browser):
    pnpm = shutil.which("pnpm")
    if not pnpm or not shutil.which("go") or not shutil.which("node"):
        raise SystemExit("请先安装 Go、Node.js 和 pnpm")
    run("安装锁定依赖", pnpm, "install", "--frozen-lockfile", "--ignore-scripts", "--prefer-offline", cwd=WEB)
    run("前端生产构建", pnpm, "run", "build", cwd=WEB)
    run("前端类型", pnpm, "run", "typecheck", cwd=WEB)
    with tempfile.TemporaryDirectory(prefix="nexus-verify-") as name:
        tmp = Path(name)
        run("导出契约", "go", "run", "-tags", TAGS, "./cmd/colab-nexus", "openapi",
            "--out", tmp / "openapi.json")
        same(tmp / "openapi.json", API / "openapi.json")
        run("生成前端类型", pnpm, "exec", "openapi-typescript", "src/shared/api/openapi.json",
            "-o", tmp / "schema.generated.ts", cwd=WEB)
        same(tmp / "schema.generated.ts", API / "schema.generated.ts")
        run("前端单元测试", "node", "--test", *sorted((WEB / "tests").glob("*.test.js")), cwd=WEB)
        run("发行校验器测试", sys.executable, "-I", "-B", "scripts/test-verify-release.py")
        run("发行与安装边界测试", sys.executable, "-I", "-B", "scripts/test-packaging-guards.py")
        if os.name == "nt":
            for script in ("lifecycle", "reuse", "install", "bootstrap", "window"):
                run(f"Windows 离线安装 {script}", "powershell.exe", "-NoProfile", "-NonInteractive",
                    "-STA", "-ExecutionPolicy", "RemoteSigned", "-File", f"deploy/windows/test-wsl2-{script}.ps1")
        run("Go 静态检查", "go", "vet", "-tags", TAGS, "./...")
        run("Go 全量测试", "go", "test", "-count=1", "-tags", TAGS, "./...")
        if browser:
            binary = tmp / ("panel.exe" if os.name == "nt" else "panel")
            run("编译演练面板", "go", "build", "-trimpath", "-tags", TAGS, "-o", binary, "./cmd/colab-nexus")
            for script in ("query_scope", "layout_and_gateway", "session_tab_sync", "account_transfer", "background_resume"):
                run(f"浏览器 {script}", sys.executable, "-B", "-X", "utf8", WEB / "tests" / (script + ".py"), binary, "-v")
    if (ROOT / ".git").exists():
        run("未暂存改动检查", "git", "diff", "--check")
        run("暂存改动检查", "git", "diff", "--cached", "--check")
    print("验收完成，未执行提交、上传或部署。")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--browser", action="store_true", help="追加本机 Playwright 演练，需预先安装 Chromium")
    verify(parser.parse_args().browser)
