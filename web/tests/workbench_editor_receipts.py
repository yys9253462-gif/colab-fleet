"""演练工作台保存真实合成文本，延迟回执以验证草稿和节点切换。"""

import re
import time
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import TimeoutError as BrowserTimeout

from browser_simulation import login, simulation


class WorkbenchEditorReceiptsTest(unittest.TestCase):
    def test_edits_during_save(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                db.executemany("""INSERT INTO pool_nodes(id,name,gpu_type,mode,created_at,updated_at,last_heartbeat_at)
                                  VALUES(?,?,'T4','simulation',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""",
                               [("edit-a", "演练甲"), ("edit-b", "演练乙")])
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("继续输入", "新文件改名", "切换后成功", "切换后失败", "返回原节点", "两卡都在保存"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check_case(page, origin, api, headers, case)
                            finally:
                                page.close()
                finally:
                    context.close()

    def check_case(self, page, origin, api, headers, case):
        # 两个宽度共用演练文件系统，每组的排他新建都必须使用先前不存在的路径。
        suffix = str(page.viewport_size["width"]) + ".txt"
        first_path, second_path, other_path = ("first-" + suffix, "second-" + suffix, "other-" + suffix)
        endpoint = lambda node: f"/api/workbench/edit-{node}/files/content"
        url = lambda node: origin + f"/#/workbench?nodeId=edit-{node}&tab=files"
        for node, name in (("a", "alpha.txt"), ("b", "beta.txt")):
            self.assertTrue(api.put(endpoint(node), data={"path": name, "content": "初始文本"}, headers=headers).ok)

        def read(node, name):
            response = api.get(endpoint(node), params={"path": name}, headers=headers)
            self.assertTrue(response.ok)
            return response.json()["content"]

        pending, errors = [], []
        pending_b = []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)

        def delay_a(route):
            if route.request.method == "PUT" and not pending:
                # 成功场景先让演练服务真实写入，然后只延迟浏览器收到回执的时刻。
                pending.append((route, None if case == "切换后失败" else route.fetch()))
            else:
                route.continue_()

        # expect_request 仅确认浏览器发出了 PUT，拦截器的本地 fetch 此时可能尚未返回。
        def wait_for_reply(queue):
            # 等 Python 拦截器真正收妥回执。页面上下文可能切换，不用页面的 Promise 代替队列状态。
            deadline = time.monotonic() + 5
            while not queue:
                if time.monotonic() > deadline:
                    self.fail("等待演练服务的保存回执超时")
                page.wait_for_timeout(10)

        page.route(origin + endpoint("a"), delay_a)
        page.goto(url("a"))
        editor = page.get_by_role("dialog")
        text = editor.locator("textarea")
        save = editor.get_by_role("button", name=re.compile("保存文件"))

        def edit(name):
            page.get_by_role("button", name=name, exact=True).click()
            editor.get_by_role("button", name="切到编辑", exact=True).click()
            text.wait_for()

        if case == "新文件改名":
            page.get_by_role("button", name="新建文件", exact=True).click()
            path = editor.get_by_placeholder("例如：check.py")
            path.fill(first_path)
        else:
            edit("alpha.txt")
        text.fill("已提交第一版")
        with page.expect_request(lambda r: r.method == "PUT" and r.url.endswith(endpoint("a"))):
            save.click()
        wait_for_reply(pending)

        if case == "继续输入":
            text.fill("继续输入的第二版")
        elif case == "新文件改名":
            path.fill(second_path)
        else:
            page.goto(url("b"))
            if case == "返回原节点":
                page.get_by_role("button", name="beta.txt", exact=True).wait_for()
                page.goto(url("a"))
                page.get_by_role("button", name="新建文件", exact=True).click()
                editor.get_by_placeholder("例如：check.py").fill(other_path)
            else:
                edit("beta.txt")
            text.fill("乙文件独立草稿")
            ready_before_a = save.is_visible() and save.is_enabled()
            if case == "两卡都在保存" and ready_before_a:
                def delay_b(route):
                    pending_b.append((route, route.fetch()))
                page.route(origin + endpoint("b"), delay_b, times=1)
                with page.expect_request(lambda r: r.method == "PUT" and r.url.endswith(endpoint("b"))):
                    save.click()
                wait_for_reply(pending_b)

        route, upstream = pending[0]
        version = route.request.post_data_json["expected_etag"]
        if case == "新文件改名":
            self.assertEqual(version, "new")
        else:
            self.assertRegex(version, r"^[0-9a-f]{64}$")
        with page.expect_response(lambda r: r.request.method == "PUT" and r.url.endswith(endpoint("a"))):
            if upstream is None:
                route.fulfill(status=503, json={"detail": "甲文件临时保存失败"})
            else:
                self.assertTrue(upstream.ok)
                route.fulfill(response=upstream)
        try:
            editor.wait_for(state="hidden", timeout=500)
            still_open = False
        except BrowserTimeout:
            still_open = True
        # 普通用户能看到 toast 和弹窗退场的最终状态。
        if case in ("继续输入", "新文件改名"):
            page.get_by_test_id("nexus-toast-stack").get_by_text(re.compile("已保存")).first.wait_for()
            original = "alpha.txt" if case == "继续输入" else first_path
            self.assertEqual(read("a", original), "已提交第一版")
            self.assertTrue(still_open, "服务只收到第一版，回执却关掉了含后续编辑的窗口")
            self.assertTrue(editor.get_by_text(re.compile("有未保存更改")).is_visible(),
                            "旧回执把尚未保存的编辑清成已保存")
            self.assertEqual(text.input_value(), "继续输入的第二版" if case == "继续输入" else "已提交第一版")
            self.assertIn("未保存", page.get_by_test_id("nexus-toast-stack").inner_text())
            dest = "alpha.txt" if case == "继续输入" else second_path
            expected = text.input_value()
            with page.expect_response(lambda r: r.request.method == "PUT" and r.url.endswith(endpoint("a")) and r.ok):
                text.press("Control+s")
            editor.wait_for(state="hidden")
            self.assertEqual(read("a", dest), expected)
        else:
            old_toast = page.get_by_test_id("nexus-toast-stack").get_by_text(
                re.compile("alpha.txt|甲文件临时保存失败|保存远端文件失败")).first.is_visible()
            self.assertEqual((ready_before_a, still_open, old_toast), (True, True, False),
                             "乙编辑器应能保存、保持打开，且不显示甲的回执")
            self.assertTrue(editor.get_by_text(re.compile("有未保存更改")).is_visible())
            self.assertEqual(text.input_value(), "乙文件独立草稿")
            dest_node, dest_path = ("a", other_path) if case == "返回原节点" else ("b", "beta.txt")
            if case == "两卡都在保存":
                self.assertTrue(editor.get_by_role("button", name="保存中...", exact=True).is_disabled(),
                                "旧回执解除了新保存的忙状态")
            with page.expect_response(lambda r: r.request.method == "PUT" and r.url.endswith(endpoint(dest_node)) and r.ok):
                if pending_b:
                    b_route, b_reply = pending_b[0]
                    self.assertTrue(b_reply.ok)
                    b_route.fulfill(response=b_reply)
                else:
                    save.click()
            editor.wait_for(state="hidden")
            self.assertEqual(read(dest_node, dest_path), "乙文件独立草稿")
            self.assertEqual(read("a", "alpha.txt"), "初始文本" if case == "切换后失败" else "已提交第一版")
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        self.assertFalse([e for e in errors if not e.startswith("Failed to load resource: the server responded with a status of 503")])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
