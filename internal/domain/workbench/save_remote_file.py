import base64
import datetime
import errno
import hashlib
import json
import os
import stat
import sys
import tempfile
import uuid

_O_NOFOLLOW = getattr(os, "O_NOFOLLOW", 0)
_O_NONBLOCK = getattr(os, "O_NONBLOCK", 0)
_O_DIRECTORY = getattr(os, "O_DIRECTORY", 0)
_O_CLOEXEC = getattr(os, "O_CLOEXEC", 0)
_USE_DIR_FD = (
    os.name == "posix"
    and os.open in os.supports_dir_fd
    and _O_NOFOLLOW != 0
    and _O_DIRECTORY != 0
)
_MAX_LOCK_HASH_BYTES = 10 * 1024 * 1024


def format_mtime(ts):
    return datetime.datetime.fromtimestamp(ts, datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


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


def _write_staged_fd(fd, length):
    hasher = hashlib.sha256()
    with os.fdopen(fd, "wb") as staged:
        remaining = length
        while remaining:
            block = sys.stdin.buffer.read(min(remaining, 256 * 1024))
            if not block or staged.write(block) != len(block):
                raise OSError("文件未完整写入")
            hasher.update(block)
            remaining -= len(block)
        staged.flush()
        new_st = os.fstat(staged.fileno())
        os.fsync(staged.fileno())
    return hasher.hexdigest(), new_st


def _needs_in_place(old_st, new_st):
    return (
        old_st.st_nlink > 1
        or (old_st.st_uid, old_st.st_gid) != (new_st.st_uid, new_st.st_gid)
        or bool(old_st.st_mode & (stat.S_ISUID | stat.S_ISGID))
    )


def _hash_fd(fd):
    os.lseek(fd, 0, os.SEEK_SET)
    h = hashlib.sha256()
    total = 0
    while True:
        chunk = os.read(fd, 256 * 1024)
        if not chunk:
            break
        total += len(chunk)
        if total > _MAX_LOCK_HASH_BYTES:
            return None
        h.update(chunk)
    return h.hexdigest()


def _hash_path(path):
    h = hashlib.sha256()
    total = 0
    with open(path, "rb") as f:
        while True:
            chunk = f.read(256 * 1024)
            if not chunk:
                break
            total += len(chunk)
            if total > _MAX_LOCK_HASH_BYTES:
                return None
            h.update(chunk)
    return h.hexdigest()


def _close_fds(fds):
    for fd in fds:
        try:
            os.close(fd)
        except OSError:
            pass


def _push_symlink(root_real, stack, parts, dest):
    if os.path.isabs(dest):
        norm = os.path.normpath(dest)
        prefix = root_real.rstrip("/") + "/"
        if norm == root_real:
            target_parts = []
        elif norm.startswith(prefix):
            target_parts = [p for p in norm[len(prefix):].split("/") if p]
        else:
            raise SystemExit("PATH_ESCAPE")
        _close_fds(stack[1:])
        del stack[1:]
        parts[:0] = target_parts
    else:
        parts[:0] = [p for p in dest.split("/") if p]


def resolve_in_root(root_real, rel, create_parents=False, follow_final=True):
    parts = [p for p in rel.split("/") if p]
    if not parts:
        raise SystemExit("PATH_ESCAPE")
    root_fd = os.open(root_real, os.O_RDONLY | _O_DIRECTORY | _O_CLOEXEC)
    stack = [root_fd]
    links_left = 40
    try:
        while parts:
            seg = parts.pop(0)
            if seg in ("", "."):
                continue
            if seg == "..":
                if len(stack) <= 1:
                    raise SystemExit("PATH_ESCAPE")
                os.close(stack.pop())
                continue
            if parts:
                try:
                    stack.append(os.open(seg, os.O_RDONLY | _O_DIRECTORY | _O_NOFOLLOW | _O_CLOEXEC, dir_fd=stack[-1]))
                    continue
                except FileNotFoundError:
                    if not create_parents:
                        raise
                    try:
                        os.mkdir(seg, 0o777, dir_fd=stack[-1])
                    except FileExistsError:
                        pass
                    try:
                        stack.append(os.open(seg, os.O_RDONLY | _O_DIRECTORY | _O_NOFOLLOW | _O_CLOEXEC, dir_fd=stack[-1]))
                        continue
                    except OSError as err:
                        if err.errno not in (errno.ELOOP, errno.ENOTDIR):
                            raise
                except OSError as err:
                    if err.errno not in (errno.ELOOP, errno.ENOTDIR):
                        raise
                st = os.lstat(seg, dir_fd=stack[-1])
                if not stat.S_ISLNK(st.st_mode):
                    raise SystemExit("父路径不是目录")
                links_left -= 1
                if links_left < 0:
                    raise SystemExit("PATH_ESCAPE")
                _push_symlink(root_real, stack, parts, os.readlink(seg, dir_fd=stack[-1]))
                continue
            if follow_final:
                try:
                    st = os.lstat(seg, dir_fd=stack[-1])
                except FileNotFoundError:
                    parent_fd = stack.pop()
                    _close_fds(stack)
                    return parent_fd, seg
                if stat.S_ISLNK(st.st_mode):
                    links_left -= 1
                    if links_left < 0:
                        raise SystemExit("PATH_ESCAPE")
                    _push_symlink(root_real, stack, parts, os.readlink(seg, dir_fd=stack[-1]))
                    if not parts:
                        raise SystemExit("PATH_ESCAPE")
                    continue
            parent_fd = stack.pop()
            _close_fds(stack)
            return parent_fd, seg
        raise SystemExit("PATH_ESCAPE")
    except BaseException:
        _close_fds(stack)
        raise


def update_inode_fd(parent_fd, cur_fd, tmp_name):
    bak_name = ".nexus-restore-" + uuid.uuid4().hex
    staged_fd = None
    bak_fd = None
    keep_backup = False
    try:
        staged_fd = os.open(tmp_name, os.O_RDONLY | _O_NOFOLLOW | _O_NONBLOCK | _O_CLOEXEC, dir_fd=parent_fd)
        bak_fd = os.open(bak_name, os.O_CREAT | os.O_EXCL | os.O_RDWR | _O_NOFOLLOW | _O_CLOEXEC, 0o600, dir_fd=parent_fd)
        s_fd, c_fd, b_fd = staged_fd, cur_fd, bak_fd
        staged_fd = cur_fd = bak_fd = None
        with os.fdopen(s_fd, "rb") as staged, os.fdopen(c_fd, "r+b", buffering=0) as current:
            with os.fdopen(b_fd, "w+b") as backup:
                copy_complete(current, backup)
                try:
                    copy_complete(staged, current)
                except OSError:
                    try:
                        copy_complete(backup, current)
                    except OSError as err:
                        keep_backup = True
                        raise OSError("还原也失败，原内容已保存在 " + bak_name) from err
                    raise
            return format_mtime(os.fstat(current.fileno()).st_mtime)
    finally:
        _close_fds([fd for fd in (staged_fd, cur_fd, bak_fd) if fd is not None])
        if not keep_backup:
            try:
                os.unlink(bak_name, dir_fd=parent_fd)
            except FileNotFoundError:
                pass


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
            return format_mtime(os.fstat(current.fileno()).st_mtime)
        finally:
            if not keep_backup:
                os.unlink(backup.name)


def _save_with_dir_fd(root, rel, length, expected_etag, expected_mtime):
    import fcntl

    parent_fd, leaf = resolve_in_root(root, rel, create_parents=True, follow_final=True)
    tmp_name = ".nexus-edit-" + uuid.uuid4().hex
    had_old = False
    try:
        try:
            chk_fd = os.open(leaf, os.O_WRONLY | _O_NOFOLLOW | _O_NONBLOCK | _O_CLOEXEC, dir_fd=parent_fd)
        except FileNotFoundError:
            if expected_etag not in ("", "new") or expected_mtime:
                raise SystemExit("VERSION_CONFLICT")
        else:
            try:
                if not stat.S_ISREG(os.fstat(chk_fd).st_mode):
                    raise SystemExit("目标不是普通文件")
                if expected_etag == "new":
                    raise SystemExit("VERSION_CONFLICT")
                had_old = True
            finally:
                os.close(chk_fd)

        tmp_fd = os.open(tmp_name, os.O_CREAT | os.O_EXCL | os.O_WRONLY | _O_NOFOLLOW | _O_CLOEXEC, 0o600 if had_old else 0o666, dir_fd=parent_fd)
        new_etag, new_st = _write_staged_fd(tmp_fd, length)

        cur_fd = None
        try:
            try:
                cur_fd = os.open(leaf, os.O_RDWR | _O_NOFOLLOW | _O_NONBLOCK | _O_CLOEXEC, dir_fd=parent_fd)
            except FileNotFoundError:
                if expected_etag not in ("", "new") or expected_mtime:
                    raise SystemExit("VERSION_CONFLICT")
                try:
                    os.link(tmp_name, leaf, src_dir_fd=parent_fd, dst_dir_fd=parent_fd, follow_symlinks=False)
                except FileExistsError:
                    raise SystemExit("VERSION_CONFLICT")
                final_mtime = format_mtime(os.lstat(leaf, dir_fd=parent_fd).st_mtime)
            else:
                old = os.fstat(cur_fd)
                if not stat.S_ISREG(old.st_mode):
                    raise SystemExit("目标不是普通文件")
                fcntl.flock(cur_fd, fcntl.LOCK_EX)
                old = os.fstat(cur_fd)
                # 等待旧文件锁期间，其他保存者可能已原子替换文件。
                try:
                    current = os.lstat(leaf, dir_fd=parent_fd)
                except FileNotFoundError:
                    raise SystemExit("VERSION_CONFLICT")
                if not os.path.samestat(old, current):
                    raise SystemExit("VERSION_CONFLICT")
                if expected_mtime and format_mtime(old.st_mtime) != expected_mtime:
                    raise SystemExit("VERSION_CONFLICT")
                if expected_etag:
                    cur_etag = _hash_fd(cur_fd)
                    if cur_etag is None or cur_etag.lower() != expected_etag.lower():
                        raise SystemExit("VERSION_CONFLICT")
                if _needs_in_place(old, new_st):
                    hand_fd = cur_fd
                    cur_fd = None
                    final_mtime = update_inode_fd(parent_fd, hand_fd, tmp_name)
                else:
                    chmod_fd = os.open(tmp_name, os.O_RDONLY | _O_NOFOLLOW | _O_CLOEXEC, dir_fd=parent_fd)
                    try:
                        os.fchmod(chmod_fd, stat.S_IMODE(old.st_mode))
                    finally:
                        os.close(chmod_fd)
                    os.replace(tmp_name, leaf, src_dir_fd=parent_fd, dst_dir_fd=parent_fd)
                    final_mtime = format_mtime(os.lstat(leaf, dir_fd=parent_fd).st_mtime)
        finally:
            if cur_fd is not None:
                os.close(cur_fd)
        print(json.dumps({"size": length, "etag": new_etag, "modified_at": final_mtime}))
    finally:
        try:
            os.unlink(tmp_name, dir_fd=parent_fd)
        except FileNotFoundError:
            pass
        os.close(parent_fd)


def _save_fallback(root, rel, length, expected_etag, expected_mtime):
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
        if expected_etag == "new":
            raise SystemExit("VERSION_CONFLICT")
        os.close(os.open(target, os.O_WRONLY))
    elif expected_etag not in ("", "new") or expected_mtime:
        raise SystemExit("VERSION_CONFLICT")

    tmp = os.path.join(parent, ".nexus-edit-" + uuid.uuid4().hex)
    fd = os.open(tmp, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600 if old else 0o666)
    try:
        new_etag, new_st = _write_staged_fd(fd, length)
        try:
            latest = os.stat(target)
        except FileNotFoundError:
            latest = None
        if latest is None:
            if expected_etag not in ("", "new") or expected_mtime:
                raise SystemExit("VERSION_CONFLICT")
            try:
                os.link(tmp, target)
            except FileExistsError:
                raise SystemExit("VERSION_CONFLICT")
            final_mtime = format_mtime(os.stat(target).st_mtime)
        else:
            if not stat.S_ISREG(latest.st_mode):
                raise SystemExit("目标不是普通文件")
            if expected_mtime and format_mtime(latest.st_mtime) != expected_mtime:
                raise SystemExit("VERSION_CONFLICT")
            if expected_etag:
                cur_etag = _hash_path(target)
                if cur_etag is None or cur_etag.lower() != expected_etag.lower():
                    raise SystemExit("VERSION_CONFLICT")
            if _needs_in_place(latest, new_st):
                final_mtime = update_inode(target, tmp)
            else:
                os.chmod(tmp, stat.S_IMODE(latest.st_mode))
                os.replace(tmp, target)
                final_mtime = format_mtime(os.stat(target).st_mtime)
        print(json.dumps({"size": length, "etag": new_etag, "modified_at": final_mtime}))
    finally:
        try:
            os.unlink(tmp)
        except FileNotFoundError:
            pass


def save_file(root_b64, path_b64, length, expected_etag="", expected_mtime=""):
    root = os.path.realpath(base64.b64decode(root_b64).decode("utf-8"))
    rel = base64.b64decode(path_b64).decode("utf-8")
    if _USE_DIR_FD:
        _save_with_dir_fd(root, rel, length, expected_etag, expected_mtime)
    else:
        _save_fallback(root, rel, length, expected_etag, expected_mtime)
