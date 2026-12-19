"""离线核对统一图形入口与 ZIP，不执行 EXE，也不启动 WSL。"""
import hashlib
from pathlib import Path
import stat
import struct
import sys
import zipfile


def require(ok, message):
    if not ok:
        raise SystemExit(message)


def check_launcher(exe, archive=None):
    win = "colab-nexus-v2-windows-amd64.exe"
    require(0 < exe.stat().st_size <= 256 << 20, "Windows 程序大小异常")
    content = exe.read_bytes()
    require(len(content) >= 64 and content.startswith(b"MZ"), "缺少 Windows EXE 标头")
    pe = struct.unpack_from("<I", content, 0x3C)[0]
    require(pe >= 64 and pe + 24 + 70 <= len(content) and content[pe:pe + 6] == b"PE\0\0\x64\x86",
            "需要 Windows x64 程序")
    size = struct.unpack_from("<H", content, pe + 20)[0]
    require(size >= 70 and pe + 24 + size <= len(content) and content[pe + 24:pe + 26] == b"\x0b\x02",
            "Windows 程序 PE 可选头无效")
    require(struct.unpack_from("<H", content, pe + 24 + 68)[0] == 2, "双击 Windows EXE 会创建终端窗口")
    if archive:
        with zipfile.ZipFile(archive) as package:
            infos = package.infolist()
            names = [info.filename for info in infos]
            required = {win, "使用说明.txt", "LICENSE"}
            require(len(names) == len(set(names)) and
                    set(names) in (required, required | {"THIRD-PARTY-NOTICES.txt"}),
                    "Windows ZIP 应只包含统一 EXE、使用说明及许可文件")
            for info in infos:
                mode = stat.S_IFMT(info.external_attr >> 16)
                require(info.orig_filename == info.filename and "/" not in info.filename and "\\" not in info.filename
                        and ":" not in info.filename and not (info.flag_bits & 1)
                        and mode in (0, stat.S_IFREG) and info.file_size > 0,
                        f"Windows ZIP 存在不安全、加密或空成员：{info.filename}")
            require(package.testzip() is None, "Windows ZIP 内容校验损坏")
            require(package.getinfo(win).file_size == len(content), "ZIP 内 EXE 长度不符")
            with package.open(win) as entry:
                require(hashlib.file_digest(entry, "sha256").digest() == hashlib.sha256(content).digest(),
                        "ZIP 内 EXE 与独立下载件不一致")


if __name__ == "__main__":
    require(len(sys.argv) in (2, 3), "用法：python test-cloud-gui.py <统一 EXE> [Windows ZIP]")
    check_launcher(*map(Path, sys.argv[1:]))
    print("通过：Windows 统一图形启动器")
