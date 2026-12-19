# 只写公开的模型标识和可选的原始开卡时间，禁止复制启动参数或环境。
python3 -I - 2>/dev/null <<'__NEXUS_MODEL_METADATA__' || echo '[提示] 无法发布模型信息，其他面板可能无法识别本模型' >&2
import os
import tempfile
import stat

target = "/tmp/nexus_model_{{PORT}}.json"
if os.path.islink(target):
    raise SystemExit(1)
try:
    lst = os.lstat(target)
except FileNotFoundError:
    pass
else:
    if not stat.S_ISREG(lst.st_mode):
        raise SystemExit(1)
    if hasattr(os, "geteuid") and lst.st_uid != os.geteuid():
        print("[提示] 已跳过其他用户的模型清单，未写入模型信息")
        raise SystemExit(0)
fd, staging = tempfile.mkstemp(dir="/tmp", prefix=".nexus-model-")
try:
    with os.fdopen(fd, "wb") as out:
        out.write(b'{{MODEL_JSON}}')
    os.replace(staging, target)
finally:
    try:
        os.unlink(staging)
    except FileNotFoundError:
        pass
__NEXUS_MODEL_METADATA__
