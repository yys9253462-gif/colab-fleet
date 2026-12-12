"""工作台合成回归，核对失败响应与合法空文件，日志不记录服务器正文。"""

import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from browser_simulation import login, simulation


NODE = "workbench-integrity"
FILES = f"/api/workbench/{NODE}/files"
NAME = "report.txt"
TEXT = "测试数据 ✓\r\n第二行🙂\n"


class WorkbenchResponseIntegrityTest(unittest.TestCase):
    def test_file_and_response_integrity(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                db.execute("""INSERT INTO pool_nodes(id,name,gpu_type,mode,created_at,updated_at,last_heartbeat_at)
                              VALUES(?,'文件演练','T4','simulation',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""", (NODE,))
            for name, text in [(NAME, TEXT), ("empty.txt", "")]:
                self.assertTrue(api.put(FILES + "/content", headers=headers, data={"path": name, "content": text}).ok)
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("空响应", "残缺JSON", "无正文属性", "字节数不符", "其他节点", "路径不符", "连接中断",
                                 "合法空文件", "合法204", "普通文本回执", "历史与书签"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                page.set_default_timeout(6500)
                                self.verify(page, origin, width, case)
                            finally:
                                page.close()
                finally:
                    context.close()

    def verify(self, page, origin, width, case):
        url = origin + f"/#/workbench?nodeId={NODE}"
        if case == "历史与书签":
            page.route("**/api/workbench/*/exec/history?*", lambda r: r.fulfill(
                status=200, content_type="application/json", body='{"items":['))
            page.route("**/api/workbench/snippets", lambda r: r.fulfill(
                status=200, content_type="application/json", body=""))
            page.goto(url)
            for bad, empty in (("执行历史加载失败", "当前节点尚无历史执行记录"), ("命令书签加载失败", "暂无命令书签")):
                failed = page.get_by_role("alert").filter(has_text=bad)
                failed.or_(page.get_by_text(empty, exact=False)).first.wait_for()
                self.assertTrue(failed.is_visible(), "损坏的列表被误报为没有记录")
            return

        page.goto(url + "&tab=files")
        page.get_by_role("button", name=NAME, exact=True).wait_for()
        if case in ("合法204", "普通文本回执"):
            def create(route):
                self.assertTrue(route.fetch().ok)
                if case == "合法204":
                    route.fulfill(status=204, content_type="application/json")
                else:
                    route.fulfill(status=200, content_type="text/plain", body="OK")

            page.route("**" + FILES + "/mkdir", create)
            folder = f"sample-{width}-" + ("204" if case == "合法204" else "text")
            page.get_by_role("button", name="建目录", exact=True).click()
            page.get_by_placeholder("例如：scripts 或 outputs").fill(folder)
            page.get_by_role("button", name="确认创建", exact=True).click()
            page.get_by_role("button", name=folder, exact=True).wait_for()
            return

        name = "empty.txt" if case == "合法空文件" else NAME
        entry = page.get_by_role("button", name=name, exact=True)
        button = page.get_by_role("row").filter(has=entry).get_by_title("下载该文本文件到本地")
        dialog = page.get_by_role("dialog")
        edit = dialog.get_by_role("button", name="切到编辑", exact=True)
        toast = page.get_by_test_id("nexus-toast-stack")
        if case != "合法空文件":
            downloads = []
            page.on("download", lambda _: downloads.append(True))

            def broken(route):
                if case == "连接中断":
                    route.abort("connectionreset")
                elif case in ("空响应", "残缺JSON"):
                    route.fulfill(status=200, content_type="application/json", body="" if case == "空响应" else '{"content":')
                else:
                    payload = dict(node_id=NODE, path=NAME, content=TEXT, size=len(TEXT.encode()))
                    if case == "无正文属性":
                        del payload["content"]
                    elif case == "字节数不符":
                        payload["size"] = len(TEXT)
                    elif case == "其他节点":
                        payload["node_id"] = "another"
                    elif case == "路径不符":
                        payload["path"] = "other.txt"
                    route.fulfill(json=payload)

            pattern = "**" + FILES + "/content?*"
            page.route(pattern, broken)
            button.click()
            toast.get_by_text(re.compile("下载文本文件")).first.wait_for()
            failed = toast.get_by_text(re.compile("下载文本文件.*失败")).first.is_visible()
            entry.click()
            read_failure = toast.get_by_text("读取文件内容失败", exact=True)
            read_failure.or_(edit).first.wait_for()
            if read_failure.is_visible():
                dialog.wait_for(state="hidden")
            self.assertTrue(failed and not downloads and read_failure.is_visible() and not edit.is_visible(),
                            f"不完整文件产生下载或可编辑结果，下载次数 {len(downloads)}，可编辑 {edit.is_visible()}")
            page.unroute(pattern, broken)

        # 正常空文件与故障后原文件均可下载、打开，UTF-8 字节与实际回执一致。
        expected = "" if case == "合法空文件" else TEXT
        with page.expect_download() as received:
            button.click()
        self.assertTrue(Path(received.value.path()).read_bytes() == expected.encode(), "下载内容不一致")
        entry.click()
        edit.click()
        self.assertTrue(dialog.locator("textarea").input_value() == expected.replace("\r\n", "\n"), "编辑器内容不一致")


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
