"""验证正式打包的云卡入口；不执行安装、授权或启动发行版。"""
import hashlib
from pathlib import Path
import struct
import sys
import zipfile


def subsystem(content):
    pe_offset = struct.unpack_from("<I", content, 0x3C)[0]
    assert content[pe_offset:pe_offset + 4] == b"PE\0\0", "缺少 Windows PE 标头"
    return struct.unpack_from("<H", content, pe_offset + 24 + 68)[0]


cloud = Path(sys.argv[1]).read_bytes()
assert subsystem(cloud) == 2, "双击云卡 EXE 会创建终端窗口"
if len(sys.argv) > 2:
    with zipfile.ZipFile(sys.argv[2]) as package:
        direct = package.read("安装或打开 Colab 云卡.exe")
        desktop = package.read("colab-nexus-v2-windows-amd64.exe")
    assert hashlib.sha256(cloud).digest() == hashlib.sha256(direct).digest()
    assert subsystem(desktop) == 3, "普通桌面版需要保留控制台"
print("通过：云卡图形子系统及安装包入口")
