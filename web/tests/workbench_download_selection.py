"""同时下载演练节点的合成文本，核对逐文件忙状态、真实字节及失败重试。"""

import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path
from urllib.parse import parse_qs, quote, urlsplit

from playwright.sync_api import TimeoutError as BrowserTimeout

from browser_simulation import login, simulation


SHARED = "同名 + 记录.txt"
OTHER = "另一份.txt"
RETRY = "重试.txt"
FILES = {("a", SHARED): "演练甲的共享文件\r\n第一行 🙂\n",
         ("a", OTHER): "演练甲另一个文件\n末尾无换行",
         ("a", "资料/" + SHARED): "演练甲子目录\r\n",
         ("b", SHARED): "演练乙的共享文件\n完全不同的字节",
         ("b", "仅乙节点.txt"): ""}


class WorkbenchDownloadSelectionTest(unittest.TestCase):
    def test_downloads_are_scoped_to_node_and_path(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                db.executemany("""INSERT INTO pool_nodes(id,name,gpu_type,mode,created_at,updated_at,last_heartbeat_at)
                                  VALUES(?,?,'T4','simulation',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""",
                               [("download-a", "下载演练甲"), ("download-b", "下载演练乙")])

            def put(node, path, content):
                res = api.put(f"/api/workbench/download-{node}/files/content", headers=headers,
                              data={"path": path, "content": content})
                self.assertTrue(res.ok, "写入演练文件失败")

            for (node, path), content in FILES.items():
                put(node, path, content)
            put("a", "不支持.bin", "占位文本")
            put("a", "超过上限.txt", "x" * (2 * 1024 * 1024 + 1))
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("同节点不同文件", "跨节点同名", "同节点跨目录", "真实失败和重试", "重复与范围"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check_case(page, origin, api, headers, put, case)
                            finally:
                                page.close()
                finally:
                    context.close()
        self.assertFalse(Path(data).exists())

    def check_case(self, page, origin, api, headers, put, case):
        page.set_default_timeout(5500)
        held = {}
        reads, downloads, errors = [], [], []
        if case == "真实失败和重试":
            put("a", RETRY, "将临时移除")

        def content(route):
            parsed = urlsplit(route.request.url)
            node = parsed.path.split("/")[-3].removeprefix("download-")
            path = parse_qs(parsed.query)["path"][0]
            key = (node, path)
            reads.append(key)
            response = route.fetch()
            if not response.ok or path == RETRY:
                route.fulfill(response=response)
            else:
                held[key] = (route, response)
                page.evaluate("(n) => document.documentElement.dataset.downloadsHeld = String(n)", len(held))

        page.route("**/api/workbench/*/files/content?*", content)
        page.on("download", lambda d: downloads.append(d.suggested_filename))
        page.on("pageerror", lambda exc: errors.append(str(exc)))
        page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
        page.goto(origin + "/#/workbench?nodeId=download-a&tab=files")

        def button(name):
            return page.get_by_role("row").filter(has=page.get_by_role("button", name=name, exact=True)).get_by_title("下载该文本文件到本地")

        def check_download(download, path, content):
            try:
                self.assertEqual(download.suggested_filename, path.split("/")[-1])
                self.assertTrue(Path(download.path()).read_bytes() == content.encode("utf-8"), "下载字节不属于所点的节点及路径")
            finally:
                download.delete()

        def release(key):
            route, response = held[key]
            with page.expect_download() as event:
                route.fulfill(response=response)
            check_download(event.value, key[1], FILES[key])
            if case in ("跨节点同名", "同节点跨目录"):
                node_name = "下载演练甲" if key[0] == "a" else "下载演练乙"
                source = f"{node_name} · T4 · {key[1]}"
                self.assertTrue(page.get_by_test_id("nexus-toast-stack").get_by_text(source, exact=True).is_visible(),
                                "同名文件的完成提示没有标出发起时的节点和路径")

        first = ("a", SHARED)
        primary = button(SHARED)
        primary.dblclick()
        page.locator('html[data-downloads-held="1"]').wait_for(state="attached")
        self.assertTrue(primary.is_disabled(), "同一文件读取期间仍可重复点击")
        if case == "重复与范围":
            for name in ("超过上限.txt", "不支持.bin"):
                self.assertEqual(button(name).count(), 0, "超限或非文本文件出现了下载入口")
            release(first)
            self.assertEqual(reads, [first])
            self.assertEqual(downloads, [SHARED])
        elif case == "真实失败和重试":
            removed = api.delete("/api/workbench/download-a/files", params={"path": RETRY}, headers=headers)
            self.assertTrue(removed.ok)
            try:
                with page.expect_response(lambda r: r.url.endswith("/files/content?path=" + quote(RETRY)), timeout=1500) as event:
                    button(RETRY).click()
            except BrowserTimeout:
                self.fail("另一文件读取中，独立下载请求未发出，用户也无法看到文件已不存在")
            self.assertEqual(event.value.status, 400)
            toast = page.get_by_test_id("nexus-toast-stack")
            toast.get_by_text("文件不存在", exact=False).first.wait_for()
            self.assertEqual(downloads, [])
            self.assertTrue(primary.is_disabled(), "失败的回执提前解锁了另一文件")
            put("a", RETRY, "恢复后的内容 ✓\r\n")
            with page.expect_download() as event:
                button(RETRY).click()
            check_download(event.value, RETRY, "恢复后的内容 ✓\r\n")
            release(first)
            self.assertEqual(reads, [first, ("a", RETRY), ("a", RETRY)])
        else:
            if case == "跨节点同名":
                page.get_by_label("选择目标算力节点").select_option("download-b")
                page.get_by_role("button", name="仅乙节点.txt", exact=True).wait_for()
                second = ("b", SHARED)
            elif case == "同节点跨目录":
                page.get_by_role("button", name="资料", exact=True).click()
                page.get_by_role("button", name=OTHER, exact=True).wait_for(state="hidden")
                second = ("a", "资料/" + SHARED)
            else:
                second = ("a", OTHER)
            second_button = button(second[1].split("/")[-1])
            self.assertTrue(second_button.is_enabled(), "另一个节点或目录的同名文件被提前锁住")
            second_button.click()
            try:
                page.locator('html[data-downloads-held="2"]').wait_for(state="attached", timeout=1500)
            except BrowserTimeout:
                self.fail("第二个文件按钮可点，但点击没有发出独立下载请求")
            self.assertTrue(second_button.is_disabled())
            release(second)
            self.assertTrue(second_button.is_enabled())
            if case == "同节点不同文件":
                self.assertTrue(primary.is_disabled())
            release(first)
            self.assertEqual(reads, [first, second])
            self.assertEqual(downloads, [second[1].split("/")[-1], SHARED])
        self.assertFalse([e for e in errors if not e.startswith("Failed to load resource: the server responded with a status of 400")])
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
