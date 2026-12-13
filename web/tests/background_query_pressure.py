"""后台切回后，使用真实 HTTP/1.1 连接验证悬挂的自动查询不阻塞首次导航和弹窗。"""
import re
import sys
import threading
import time
import unittest
from contextlib import contextmanager
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit

from browser_simulation import login, simulation


@contextmanager
def slow_api(origin):
    """仅延迟后台恢复后面板自己发起的 API 读取，静态文件立即转发。"""
    target = urlsplit(origin)
    assert target.hostname == "127.0.0.1"
    hold = threading.Event()
    release = threading.Event()
    reads = []
    assets = []

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *args):
            pass

        def forward(self):
            path = urlsplit(self.path).path
            if hold.is_set() and self.command == "GET":
                if path.startswith("/api/"):
                    reads.append(path)
                    release.wait(15)
                elif path.startswith("/assets/"):
                    assets.append(time.monotonic())
            conn = HTTPConnection(target.hostname, target.port, timeout=20)
            try:
                body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
                headers = dict(self.headers.items())
                headers["Connection"] = "close"
                conn.request(self.command, self.path, body, headers)
                res = conn.getresponse()
                raw = res.read()
                self.send_response(res.status)
                for k, v in res.getheaders():
                    if k.lower() not in ("connection", "transfer-encoding", "content-length", "server", "date"):
                        self.send_header(k, v)
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)
            except (ConnectionError, OSError):
                self.close_connection = True
            finally:
                conn.close()

        do_GET = do_POST = forward

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as srv:
        worker = threading.Thread(target=srv.serve_forever, daemon=True)
        worker.start()
        try:
            yield "http://127.0.0.1:" + str(srv.server_port), hold, release, reads, assets
        finally:
            release.set()
            srv.shutdown()
            worker.join()


class BackgroundPressure(unittest.TestCase):
    def test_resume_does_not_block_first_interaction(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for action in ["nav", "dialog"]:
                with self.subTest(action=action), slow_api(origin) as (url, hold, release, reads, assets):
                    ctx = login(browser, 1440, url, password)
                    try:
                        page = ctx.new_page()
                        page.goto(url + "/#/accounts")
                        page.get_by_role("button", name="算力换算器").wait_for()
                        page.wait_for_load_state("networkidle")
                        # 使用浏览器真实连接，不拦截网络或手工发送刷新请求。仅推进缓存年龄，事件须冒泡至 window。
                        page.evaluate("""() => {
                            let visible = false;
                            Object.defineProperty(document, "visibilityState", {
                                configurable:true, get: () => visible ? "visible" : "hidden"
                            });
                            Object.defineProperty(document, 'hidden', {configurable:true, get: () => !visible});
                            document.dispatchEvent(new Event("visibilitychange", {bubbles:true}));
                            const now = Date.now.bind(Date);
                            Date.now = () => now() + 75000;
                            window.resumeForTest = () => {
                                visible = true;
                                document.dispatchEvent(new Event("visibilitychange", {bubbles:true}));
                            };
                        }""")
                        hold.set()
                        page.evaluate("window.resumeForTest()")
                        page.wait_for_timeout(350)
                        button = page.get_by_role("button", name=re.compile("切换[亮暗]色模式"))
                        before = button.get_attribute("aria-label")
                        button.click()
                        self.assertNotEqual(button.get_attribute("aria-label"), before)
                        print("自动回查", action, len(reads), "条", flush=True)
                        start = time.monotonic()
                        if action == "nav":
                            page.get_by_role("link", name="显卡池", exact=True).click()
                            page.wait_for_url("**/#/gpu-pool", timeout=20000)
                        else:
                            page.get_by_role("button", name="算力换算器").click()
                            page.get_by_role("dialog").wait_for(timeout=20000)
                        elapsed = time.monotonic() - start
                        first = next((round(t - start, 2) for t in assets if t >= start), None)
                        print("首次交互", action, round(elapsed, 2), "秒，首个静态请求等待秒数", first, flush=True)
                        self.assertTrue(reads)
                        self.assertLess(elapsed, 4, "后台自动回查挤占了首次交互的模块加载连接")
                    finally:
                        release.set()
                        ctx.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
