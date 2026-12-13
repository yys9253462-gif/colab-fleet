import base64
import os
import stat
import sys
import tempfile
import uuid


def copy_complete(source, destination):
    source.seek(0)
    destination.seek(0)
    while True:
        block = source.read(256 * 1024)
        if not block:
            break
        if destination.write(block) != len(block):
            raise OSError("文件未完整写入")
    destination.truncate()
    destination.flush()
    os.fsync(destination.fileno())


def update_inode(target, staged_path):
    parent = os.path.dirname(target)
    with open(staged_path, "rb") as staged, open(target, "r+b", buffering=0) as current:
        if os.name == "posix":
            import fcntl
            fcntl.flock(current, fcntl.LOCK_EX)
        backup = tempfile.NamedTemporaryFile(dir=parent, prefix=".nexus-restore-", delete=False)
        keep_backup = False
        try:
            with backup:
                copy_complete(current, backup)
                try:
                    copy_complete(staged, current)
                except OSError:
                    try:
                        copy_complete(backup, current)
                    except OSError as err:
                        keep_backup = True
                        raise OSError("还原也失败，原内容已保存在 " + os.path.basename(backup.name)) from err
                    raise
        finally:
            if not keep_backup:
                os.unlink(backup.name)


def save_file(root_b64, path_b64, length):
    root = os.path.realpath(base64.b64decode(root_b64).decode("utf-8"))
    rel = base64.b64decode(path_b64).decode("utf-8")
    target = os.path.realpath(os.path.join(root, rel))
    if target == root or not target.startswith(root.rstrip(os.sep) + os.sep):
        raise SystemExit("PATH_ESCAPE")
    parent = os.path.dirname(target)
    os.makedirs(parent, exist_ok=True)
    try:
        old = os.stat(target)
    except FileNotFoundError:
        old = None
    if old:
        if not stat.S_ISREG(old.st_mode):
            raise SystemExit("目标不是普通文件")
        os.close(os.open(target, os.O_WRONLY))

    tmp = os.path.join(parent, ".nexus-edit-" + uuid.uuid4().hex)
    fd = os.open(tmp, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600 if old else 0o666)
    in_place = False
    try:
        with os.fdopen(fd, "wb") as staged:
            remaining = length
            while remaining:
                block = sys.stdin.buffer.read(min(remaining, 256 * 1024))
                if not block or staged.write(block) != len(block):
                    raise OSError("文件未完整写入")
                remaining -= len(block)
            staged.flush()
            if old:
                new = os.fstat(fd)
                # 通过原文件更新全部硬链接，并交给文件系统维护原属主与特殊权限位。
                in_place = (old.st_nlink > 1 or (old.st_uid, old.st_gid) != (new.st_uid, new.st_gid)
                            or bool(old.st_mode & (stat.S_ISUID | stat.S_ISGID)))
                if not in_place:
                    os.chmod(tmp, stat.S_IMODE(old.st_mode))
            os.fsync(fd)
        if in_place:
            update_inode(target, tmp)
        else:
            os.replace(tmp, target)
    finally:
        try:
            os.unlink(tmp)
        except FileNotFoundError:
            pass
    print(length)
