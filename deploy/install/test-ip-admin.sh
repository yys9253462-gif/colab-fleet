#!/usr/bin/env bash
# 本机替身固定返回脱敏匿名状态。只创建带标记列的临时库，不设置口令、不执行安装器。
set -euo pipefail
src=$(realpath "${1:-install.sh}")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
sed -n '/^ensure_admin() {$/,/^}$/p' "$src" > "$work/check"
cd "$work"
python3 -I - <<'PY'
import http.server, pathlib, sqlite3, subprocess, threading

class Status(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        assert self.path == "/api/auth/status"
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'{"initialized":true,"using_default_password":false}')
    def log_message(self,*_): pass

script=pathlib.Path("check").read_text()
assert script.startswith("ensure_admin()")
with http.server.HTTPServer(("127.0.0.1",0),Status) as srv:
    threading.Thread(target=srv.serve_forever,daemon=True).start()
    def check(allowed):
        r=subprocess.run(["bash","-eu","-c",script+"\nensure_admin"],env={
            "port":str(srv.server_port), "data":str(pathlib.Path.cwd()),"PATH":"/usr/bin:/bin"
        },stdin=subprocess.DEVNULL,capture_output=True,timeout=8)
        assert (r.returncode==0)==allowed,"未按本机管理员标记决定是否允许开放公网"
    with sqlite3.connect("nexus_v2.db") as db:
        db.execute("CREATE TABLE admin_auth(id INTEGER PRIMARY KEY,using_default_password INTEGER)")
        for flag in (1,None,2,0):
            db.execute("INSERT OR REPLACE INTO admin_auth VALUES(1,?)",(flag,))
            db.commit()
            check(flag==0)
    pathlib.Path("nexus_v2.db").rename("saved.db")
    check(False)
    assert not pathlib.Path("nexus_v2.db").exists()
    pathlib.Path("nexus_v2.db").symlink_to("saved.db")
    check(False)
    pathlib.Path("nexus_v2.db").unlink()
    pathlib.Path("saved.db").rename("nexus_v2.db")
    check(True)
    # 15-F-09：拦截父目录符号链接、WAL/SHM/journal 伴生符号链接与硬链接。
    pathlib.Path("target.bin").write_bytes(b"sidecar")
    for suffix in ("-wal", "-shm", "-journal"):
        side = pathlib.Path("nexus_v2.db" + suffix)
        side.symlink_to("target.bin")
        check(False)
        side.unlink()
    pathlib.Path("hardlink.db").hardlink_to("nexus_v2.db")
    check(False)
    pathlib.Path("hardlink.db").unlink()
    linked_dir = pathlib.Path("linked-data")
    linked_dir.symlink_to(pathlib.Path.cwd())
    r = subprocess.run(["bash", "-eu", "-c", script + "\nensure_admin"], env={
        "port": str(srv.server_port), "data": str(linked_dir), "PATH": "/usr/bin:/bin"
    }, stdin=subprocess.DEVNULL, capture_output=True, timeout=8)
    assert r.returncode != 0, "未拦截符号链接父目录"

    # S54 P2-66 场景 1：umask 077 下无 -shm/-wal 的 WAL 库调用 ensure_admin，绝不得在数据目录遗留 -shm/-wal。
    wal_dir = pathlib.Path.cwd() / "s54-wal-clean"
    wal_dir.mkdir()
    wal_db = wal_dir / "nexus_v2.db"
    with sqlite3.connect(wal_db) as db:
        db.execute("PRAGMA journal_mode=WAL")
        db.execute("CREATE TABLE admin_auth(id INTEGER PRIMARY KEY, using_default_password INTEGER)")
        db.execute("INSERT INTO admin_auth VALUES(1, 0)")
        db.commit()
        db.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    for suffix in ("-wal", "-shm"):
        (wal_dir / ("nexus_v2.db" + suffix)).unlink(missing_ok=True)
    assert sorted(p.name for p in wal_dir.iterdir()) == ["nexus_v2.db"]
    r = subprocess.run(["bash", "-eu", "-c", "umask 077\n" + script + "\nensure_admin"], env={
        "port": str(srv.server_port), "data": str(wal_dir), "PATH": "/usr/bin:/bin"
    }, stdin=subprocess.DEVNULL, capture_output=True, timeout=8)
    assert r.returncode == 0, f"S54 P2-66 场景 1 意外失败：{r.stderr.decode(errors='replace')}"
    after_files = sorted(p.name for p in wal_dir.iterdir())
    assert after_files == ["nexus_v2.db"], f"S54 P2-66 失败：umask 077 下 ensure_admin 遗留了伴生文件 {after_files}"

    # S54 P2-66 场景 2：WAL 中存在尚未 checkpoint 的最新提交（主库仍为 1，-wal 中为 0），必须准确读出最新值 0。
    wal_active_dir = pathlib.Path.cwd() / "s54-wal-active"
    wal_active_dir.mkdir()
    wal_active_db = wal_active_dir / "nexus_v2.db"
    with sqlite3.connect(wal_active_db) as db:
        db.execute("PRAGMA journal_mode=WAL")
        db.execute("CREATE TABLE admin_auth(id INTEGER PRIMARY KEY, using_default_password INTEGER)")
        db.execute("INSERT INTO admin_auth VALUES(1, 1)")
        db.commit()
        db.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    holder = sqlite3.connect(wal_active_db)
    try:
        holder.execute("PRAGMA wal_autocheckpoint=0")
        holder.execute("UPDATE admin_auth SET using_default_password=0 WHERE id=1")
        holder.commit()
        assert (wal_active_dir / "nexus_v2.db-wal").stat().st_size > 0
        r = subprocess.run(["bash", "-eu", "-c", "umask 077\n" + script + "\nensure_admin"], env={
            "port": str(srv.server_port), "data": str(wal_active_dir), "PATH": "/usr/bin:/bin"
        }, stdin=subprocess.DEVNULL, capture_output=True, timeout=8)
        assert r.returncode == 0, f"S54 P2-66 场景 2 失败：未读到活跃 -wal 中的最新管理员状态：{r.stderr.decode(errors='replace')}"
    finally:
        holder.close()

    # S54 P2-66 场景 3：源码核验 root 身份下按服务账号降权（setgroups/setgid/setuid）后再打开 SQLite。
    for token in ('"${user:-}"', "os.geteuid() == 0", "os.setgroups([])", "os.setgid", "os.setuid"):
        assert token in script, f"S54 P2-66 场景 3 失败：ensure_admin 缺少 root 降权关键调用 {token}"

    srv.shutdown()
print("通过 匿名状态隐藏默认标记时，由本机只读核验独立管理员口令（含父目录、WAL/SHM 零残留与降权防护）")
PY
