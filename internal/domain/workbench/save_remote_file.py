import base64, datetime, errno, hashlib, json, os, stat, sys, tempfile, uuid

_O_NF = getattr(os, "O_NOFOLLOW", 0)
_O_NB = getattr(os, "O_NONBLOCK", 0)
_O_DIR = getattr(os, "O_DIRECTORY", 0)
_O_CE = getattr(os, "O_CLOEXEC", 0)
_F_NF = _O_NF | _O_CE
_F_NF_NB = _F_NF | _O_NB
_F_DIR = os.O_RDONLY | _O_DIR | _F_NF
_USE_DIR_FD = os.name == "posix" and os.open in os.supports_dir_fd and _O_NF != 0 and _O_DIR != 0
_MAX_BYTES = 10 * 1024 * 1024
_SPACE_CHECK_MIN, _SPACE_RESERVE = 1024 * 1024, 4 * 1024 * 1024
_VC, _PE, _NR, _TL, _DL = "VERSION_CONFLICT", "PATH_ESCAPE", "目标不是普通文件", "IN_PLACE_FILE_TOO_LARGE", "DISK_SPACE_LOW"

def _check_free_space(target, length, in_place=False):
  if length < _SPACE_CHECK_MIN: return
  need = max(length + _SPACE_RESERVE, length * 2 if in_place else 0)
  try:
    if isinstance(target, int) and hasattr(os, "fstatvfs"):
      s = os.fstatvfs(target); av = s.f_bavail * s.f_frsize
    elif isinstance(target, str) and hasattr(os, "statvfs"):
      s = os.statvfs(target); av = s.f_bavail * s.f_frsize
    else:
      import shutil; av = shutil.disk_usage(target).free
  except Exception: return
  if av < need: raise SystemExit(_DL)

def format_mtime(ts): return datetime.datetime.fromtimestamp(ts, datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
def _emit(length, etag, mtime): print(json.dumps({"size": length, "etag": etag, "modified_at": mtime}))

def _write_all(dst, block):
  mv = memoryview(block)
  while mv:
    n = dst.write(mv)
    if n is None or n <= 0: raise OSError("文件未完整写入")
    mv = mv[n:]

def copy_complete(src, dst, max_bytes=None):
  src.seek(0); dst.seek(0); copied = 0
  while True:
    step = 262144
    if max_bytes is not None:
      rem = max_bytes - copied
      if rem < 0: raise SystemExit(_TL)
      step = min(step, rem + 1)
    block = src.read(step)
    if not block: break
    copied += len(block)
    if max_bytes is not None and copied > max_bytes: raise SystemExit(_TL)
    _write_all(dst, block)
  dst.truncate(); dst.flush(); os.fsync(dst.fileno())


def _write_staged_fd(fd, length):
  h = hashlib.sha256()
  with os.fdopen(fd, "wb") as staged:
    rem = length
    while rem:
      block = sys.stdin.buffer.read(min(rem, 262144))
      if not block: raise OSError("文件未完整写入")
      _write_all(staged, block); h.update(block); rem -= len(block)
    staged.flush(); new_st = os.fstat(staged.fileno()); os.fsync(staged.fileno())
  return h.hexdigest(), new_st

def _needs_in_place(old_st, new_st):
  return old_st.st_nlink > 1 or (old_st.st_uid, old_st.st_gid) != (new_st.st_uid, new_st.st_gid) or bool(old_st.st_mode & (stat.S_ISUID | stat.S_ISGID))

def _may_need_in_place(st):
  if st.st_nlink > 1 or bool(st.st_mode & (stat.S_ISUID | stat.S_ISGID)): return True
  return hasattr(os, "geteuid") and hasattr(os, "getegid") and (st.st_uid, st.st_gid) != (os.geteuid(), os.getegid())

def _hash_fd(fd):
  os.lseek(fd, 0, os.SEEK_SET)
  h, total = hashlib.sha256(), 0
  while True:
    chunk = os.read(fd, 262144)
    if not chunk: break
    total += len(chunk)
    if total > _MAX_BYTES: return None
    h.update(chunk)
  return h.hexdigest()

def _hash_path(path):
  with open(path, "rb") as f: return _hash_fd(f.fileno())

def _check_ver(st, hash_fn, etag, mtime):
  if mtime and format_mtime(st.st_mtime) != mtime: raise SystemExit(_VC)
  if etag:
    cur = hash_fn()
    if cur is None or cur.lower() != etag.lower(): raise SystemExit(_VC)

def _close_fds(fds):
  for fd in fds:
    try: os.close(fd)
    except OSError: pass


def _push_symlink(root_real, stack, parts, dest):
  if os.path.isabs(dest):
    r_segs = [p for p in root_real.split("/") if p]
    d_segs = [p for p in dest.split("/") if p and p != "."]
    if len(d_segs) < len(r_segs) or d_segs[:len(r_segs)] != r_segs: raise SystemExit(_PE)
    _close_fds(stack[1:]); del stack[1:]; parts[:0] = d_segs[len(r_segs):]
  else:
    parts[:0] = [p for p in dest.split("/") if p]


def resolve_in_root(root_real, rel, create_parents=False, follow_final=True):
  parts = [p for p in rel.split("/") if p]
  if not parts:
    raise SystemExit(_PE)
  stack = [os.open(root_real, os.O_RDONLY | _O_DIR | _O_CE)]
  links = 40
  try:
    while parts:
      seg = parts.pop(0)
      if seg in ("", "."):
        continue
      if seg == "..":
        if len(stack) <= 1:
          raise SystemExit(_PE)
        os.close(stack.pop())
        continue
      if parts:
        try:
          stack.append(os.open(seg, _F_DIR, dir_fd=stack[-1]))
          continue
        except FileNotFoundError:
          if not create_parents:
            raise
          try:
            os.mkdir(seg, 0o750, dir_fd=stack[-1])
          except FileExistsError:
            pass
          try:
            stack.append(os.open(seg, _F_DIR, dir_fd=stack[-1]))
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
        links -= 1
        if links < 0:
          raise SystemExit(_PE)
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
          links -= 1
          if links < 0:
            raise SystemExit(_PE)
          _push_symlink(root_real, stack, parts, os.readlink(seg, dir_fd=stack[-1]))
          if not parts:
            raise SystemExit(_PE)
          continue
      parent_fd = stack.pop()
      _close_fds(stack)
      return parent_fd, seg
    raise SystemExit(_PE)
  except BaseException:
    _close_fds(stack)
    raise


class _RestoreFailedError(OSError):
  pass


def _backup_replace(staged, cur, bak, bak_label):
  # 按体积上限备份原内容后再原地覆写，失败则自动还原。
  copy_complete(cur, bak, max_bytes=_MAX_BYTES)
  try:
    copy_complete(staged, cur)
  except OSError:
    try:
      copy_complete(bak, cur)
    except OSError as err:
      raise _RestoreFailedError("还原也失败，原内容已保存在 " + bak_label) from err
    raise


def update_inode_fd(parent_fd, cur_fd, tmp_name, expected_st=None):
  bak_name = ".nexus-restore-" + uuid.uuid4().hex
  s_fd = b_fd = None
  keep = False
  try:
    if os.fstat(cur_fd).st_size > _MAX_BYTES:
      raise SystemExit(_TL)
    s_fd = os.open(tmp_name, os.O_RDONLY | _F_NF_NB, dir_fd=parent_fd)
    if expected_st is not None and not os.path.samestat(expected_st, os.fstat(s_fd)):
      raise SystemExit(_VC)
    b_fd = os.open(bak_name, os.O_CREAT | os.O_EXCL | os.O_RDWR | _F_NF, 0o600, dir_fd=parent_fd)
    sf, cf, bf = s_fd, cur_fd, b_fd
    s_fd = cur_fd = b_fd = None
    with os.fdopen(sf, "rb") as staged, os.fdopen(cf, "r+b", buffering=0) as cur, os.fdopen(bf, "w+b") as bak:
      try:
        _backup_replace(staged, cur, bak, bak_name)
      except _RestoreFailedError:
        keep = True
        raise
      return format_mtime(os.fstat(cur.fileno()).st_mtime)
  finally:
    _close_fds([fd for fd in (s_fd, cur_fd, b_fd) if fd is not None])
    if not keep:
      try:
        os.unlink(bak_name, dir_fd=parent_fd)
      except FileNotFoundError:
        pass


def update_inode(target, staged_path):
  with open(staged_path, "rb") as staged, open(target, "r+b", buffering=0) as cur:
    if os.name == "posix":
      import fcntl
      fcntl.flock(cur, fcntl.LOCK_EX)
    if os.fstat(cur.fileno()).st_size > _MAX_BYTES:
      raise SystemExit(_TL)
    bak = tempfile.NamedTemporaryFile(dir=os.path.dirname(target), prefix=".nexus-restore-", delete=False)
    keep = False
    try:
      with bak:
        try:
          _backup_replace(staged, cur, bak, os.path.basename(bak.name))
        except _RestoreFailedError:
          keep = True
          raise
      return format_mtime(os.fstat(cur.fileno()).st_mtime)
    finally:
      if not keep:
        try:
          os.unlink(bak.name)
        except FileNotFoundError:
          pass


def _publish(tmp, leaf, exclusive, parent=None):
  where = {} if parent is None else dict(src_dir_fd=parent, dst_dir_fd=parent)
  kw = {} if parent is None else dict(dir_fd=parent)
  if not exclusive:
    os.replace(tmp, leaf, **where)
    return
  try:
    os.link(tmp, leaf, follow_symlinks=False, **where)
    return
  except FileExistsError:
    raise SystemExit(_VC)
  except OSError as e:
    if e.errno not in (errno.EPERM, errno.EXDEV, errno.ENOSYS, errno.ENOTSUP):
      raise
  # 不支持硬链接的挂载点排他新建并加排他锁后拷贝，防并发读到半成品。
  try:
    fd = os.open(leaf, os.O_WRONLY | os.O_CREAT | os.O_EXCL | _F_NF, 0o600, **kw)
  except FileExistsError:
    raise SystemExit(_VC)
  with os.fdopen(fd, "wb") as dst:
    if os.name == "posix":
      import fcntl
      fcntl.flock(dst.fileno(), fcntl.LOCK_EX)
    mine = os.fstat(dst.fileno())
    try:
      with os.fdopen(os.open(tmp, os.O_RDONLY | _F_NF, **kw), "rb") as src:
        copy_complete(src, dst)
    except OSError:
      try:
        if os.path.samestat(mine, os.lstat(leaf, **kw)):
          os.unlink(leaf, **kw)
      except FileNotFoundError:
        pass
      raise


def _save_with_dir_fd(root, rel, length, etag, mtime):
  import fcntl
  if etag == "new" and mtime:
    raise SystemExit(_VC)
  req_old = etag not in ("", "new") or bool(mtime)
  # 携带旧乐观锁时禁止提前建目录；仅新建模式先探后建防冲突污染目录树。
  if req_old:
    try:
      pfd, leaf = resolve_in_root(root, rel, False, True)
    except FileNotFoundError:
      raise SystemExit(_VC)
  elif etag == "new":
    try:
      pfd, leaf = resolve_in_root(root, rel, False, False)
    except FileNotFoundError:
      pfd, leaf = resolve_in_root(root, rel, True, False)
  else:
    pfd, leaf = resolve_in_root(root, rel, True, True)

  tmp = ".nexus-edit-" + uuid.uuid4().hex
  had_old = False
  try:
    try:
      st = os.lstat(leaf, dir_fd=pfd)
    except FileNotFoundError:
      if req_old:
        raise SystemExit(_VC)
    else:
      if etag == "new":
        raise SystemExit(_VC)
      if not stat.S_ISREG(st.st_mode):
        raise SystemExit(_NR)
      if st.st_size > _MAX_BYTES and _may_need_in_place(st):
        raise SystemExit(_TL)
      had_old = True
    _check_free_space(pfd, length, had_old and _may_need_in_place(st))
    tfd = os.open(tmp, os.O_CREAT | os.O_EXCL | os.O_WRONLY | _F_NF, 0o600 if had_old else 0o640, dir_fd=pfd)
    new_etag, new_st = _write_staged_fd(tfd, length)
    if etag == "new":
      _publish(tmp, leaf, True, pfd)
      _emit(length, new_etag, format_mtime(os.lstat(leaf, dir_fd=pfd).st_mtime))
      return

    cur_fd = None
    try:
      for attempt in range(3):
        try:
          cur_fd = os.open(leaf, os.O_RDONLY | _F_NF_NB, dir_fd=pfd)
        except FileNotFoundError:
          if req_old:
            raise SystemExit(_VC)
          _publish(tmp, leaf, False, pfd)
          final_mt = format_mtime(os.lstat(leaf, dir_fd=pfd).st_mtime)
          break
        except OSError as err:
          if err.errno == errno.EISDIR:
            raise SystemExit(_NR)
          raise
        if not stat.S_ISREG(os.fstat(cur_fd).st_mode):
          raise SystemExit(_NR)
        fcntl.flock(cur_fd, fcntl.LOCK_EX)
        old = os.fstat(cur_fd)
        try:
          same = os.path.samestat(old, os.lstat(leaf, dir_fd=pfd))
        except FileNotFoundError:
          same = False
        if not same:
          if etag or mtime or attempt == 2:
            raise SystemExit(_VC)
          os.close(cur_fd)
          cur_fd = None
          continue
        _check_ver(old, lambda: _hash_fd(cur_fd), etag, mtime)
        if _needs_in_place(old, new_st):
          if old.st_size > _MAX_BYTES:
            raise SystemExit(_TL)
          rw_fd = os.open(leaf, os.O_RDWR | _F_NF_NB, dir_fd=pfd)
          try:
            if not os.path.samestat(old, os.fstat(rw_fd)):
              os.close(rw_fd)
              rw_fd = None
              if etag or mtime or attempt == 2:
                raise SystemExit(_VC)
              os.close(cur_fd)
              cur_fd = None
              continue
            hand, rw_fd = rw_fd, None
            final_mt = update_inode_fd(pfd, hand, tmp, new_st)
          finally:
            if rw_fd is not None:
              os.close(rw_fd)
        else:
          cfd = os.open(tmp, os.O_RDONLY | _F_NF, dir_fd=pfd)
          try:
            if not os.path.samestat(new_st, os.fstat(cfd)):
              raise SystemExit(_VC)
            os.fchmod(cfd, stat.S_IMODE(old.st_mode))
          finally:
            os.close(cfd)
          os.replace(tmp, leaf, src_dir_fd=pfd, dst_dir_fd=pfd)
          final_mt = format_mtime(os.lstat(leaf, dir_fd=pfd).st_mtime)
        break
    finally:
      if cur_fd is not None:
        os.close(cur_fd)
    _emit(length, new_etag, final_mt)
  finally:
    try:
      os.unlink(tmp, dir_fd=pfd)
    except FileNotFoundError:
      pass
    os.close(pfd)


def _save_fallback(root, rel, length, etag, mtime):
  if etag == "new" and mtime: raise SystemExit(_VC)
  req_old = etag not in ("", "new") or bool(mtime)
  joined = os.path.join(root, rel); pfx = root.rstrip(os.sep) + os.sep
  p_real = os.path.realpath(os.path.dirname(joined))
  if p_real != root and not p_real.startswith(pfx): raise SystemExit(_PE)
  if etag == "new":
    target = os.path.join(p_real, os.path.basename(joined))
    if target == root or not target.startswith(pfx): raise SystemExit(_PE)
    if os.path.lexists(target): raise SystemExit(_VC)
  else:
    target = os.path.realpath(joined)
    if target == root or not target.startswith(pfx): raise SystemExit(_PE)
  parent = os.path.dirname(target)
  try: old = os.stat(target)
  except FileNotFoundError: old = None
  if old is not None:
    if not stat.S_ISREG(old.st_mode): raise SystemExit(_NR)
    if etag == "new": raise SystemExit(_VC)
    if old.st_size > _MAX_BYTES and _may_need_in_place(old): raise SystemExit(_TL)
    _check_ver(old, lambda: _hash_path(target), etag, mtime)
  else:
    if req_old: raise SystemExit(_VC)
    os.makedirs(parent, exist_ok=True)
  _check_free_space(parent, length, old is not None and _may_need_in_place(old))
  tmp = os.path.join(parent, ".nexus-edit-" + uuid.uuid4().hex)
  fd = os.open(tmp, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600 if old else 0o640)
  try:
    new_etag, new_st = _write_staged_fd(fd, length)
    if etag == "new":
      _publish(tmp, target, True); _emit(length, new_etag, format_mtime(os.stat(target).st_mtime)); return
    try: latest = os.stat(target)
    except FileNotFoundError: latest = None
    if latest is None:
      if req_old: raise SystemExit(_VC)
      _publish(tmp, target, False); final_mt = format_mtime(os.stat(target).st_mtime)
    else:
      if not stat.S_ISREG(latest.st_mode): raise SystemExit(_NR)
      _check_ver(latest, lambda: _hash_path(target), etag, mtime)
      if _needs_in_place(latest, new_st):
        if latest.st_size > _MAX_BYTES: raise SystemExit(_TL)
        final_mt = update_inode(target, tmp)
      else:
        os.chmod(tmp, stat.S_IMODE(latest.st_mode)); os.replace(tmp, target); final_mt = format_mtime(os.stat(target).st_mtime)
    _emit(length, new_etag, final_mt)
  finally:
    try: os.unlink(tmp)
    except FileNotFoundError: pass


def save_file(root_b64, path_b64, length, expected_etag="", expected_mtime=""):
  root = os.path.realpath(base64.b64decode(root_b64).decode("utf-8"))
  rel = base64.b64decode(path_b64).decode("utf-8")
  if _USE_DIR_FD:
    _save_with_dir_fd(root, rel, length, expected_etag, expected_mtime)
  else:
    _save_fallback(root, rel, length, expected_etag, expected_mtime)
