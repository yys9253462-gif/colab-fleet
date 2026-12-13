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
    srv.shutdown()
print("通过 匿名状态隐藏默认标记时，由本机只读核验独立管理员口令")
PY
