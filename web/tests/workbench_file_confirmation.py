"""节点深链接切换后，文件管理确认框只对原节点有效。"""

import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import TimeoutError as PlaywrightTimeout

from browser_simulation import login, simulation


def seed_nodes(api, headers, data):
    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as conn, conn:
        for node in ("alpha", "beta"):
            conn.execute("""INSERT INTO pool_nodes(id,name,gpu_type,mode,created_at,updated_at,last_heartbeat_at)
                    VALUES(?,?,'T4','simulation',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""", (node, node))
    for node in ("alpha", "beta"):
        seeded = api.put(f"/api/workbench/{node}/files/content", headers=headers, data={"path": f"{node}.txt", "content": node})
        assert seeded.ok, "未能准备演练文件"


class FileConfirmationTest(unittest.TestCase):
    def test_previous_node_files_hidden_while_next_directory_loads(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            seed_nodes(api, headers, data)
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.goto(origin + "/#/workbench?nodeId=alpha&tab=files")
                        old_file = page.get_by_role("button", name="alpha.txt", exact=True)
                        old_file.wait_for()
                        held = []
                        beta_path = "/api/workbench/beta/files"
                        page.route("**" + beta_path, lambda route: held.append(route))
                        with page.expect_request(lambda req: req.url.endswith(beta_path)):
                            page.goto(origin + "/#/workbench?nodeId=beta&tab=files")
                        page.evaluate("new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))")
                        self.assertFalse(old_file.is_visible(), "乙节点目录仍在加载，却能点击甲节点的文件")
                        held[0].continue_()
                        page.get_by_role("button", name="beta.txt", exact=True).wait_for()
                        self.assertFalse(old_file.is_visible())
                    finally:
                        context.close()

    def test_switching_nodes_clears_file_actions(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            seed_nodes(api, headers, data)
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for action, in_flight in [("删除", False), ("新建目录", False), ("删除", True), ("新建目录", True)]:
                        with self.subTest(width=width, action=action, in_flight=in_flight):
                            target = f"shared-{width}-{int(in_flight)}.txt"
                            if action == "删除":
                                for node in ("alpha", "beta"):
                                    seeded = api.put(origin + f"/api/workbench/{node}/files/content", headers=headers, data={"path": target, "content": node})
                                    self.assertTrue(seeded.ok)
                            page = context.new_page()
                            page.set_default_timeout(4000)
                            try:
                                changes = []
                                page.on("request", lambda req: changes.append(req.method)
                                        if "/api/workbench/" in req.url and req.method in ("POST", "DELETE", "PUT") else None)

                                def open_node(node):
                                    page.goto(origin + f"/#/workbench?nodeId={node}&tab=files")
                                    page.get_by_role("button", name=f"{node}.txt", exact=True).wait_for()

                                def open_action():
                                    if action == "删除":
                                        row = page.locator("tr").filter(has=page.get_by_role("button", name=target, exact=True))
                                        row.get_by_title("删除", exact=True).click()
                                        return page.get_by_role("dialog", name="确认删除远端路径")
                                    page.get_by_role("button", name="建目录", exact=True).click()
                                    dlg = page.get_by_role("dialog", name="新建远端目录")
                                    dlg.get_by_role("textbox").fill("独立测试目录")
                                    return dlg

                                method = "DELETE" if action == "删除" else "POST"
                                confirm = "确认删除" if action == "删除" else "确认创建"
                                held = []
                                page.route("**/api/workbench/alpha/files**", lambda r: held.append(r)
                                           if r.request.method == method else r.continue_())
                                open_node("alpha")
                                dialog = open_action()
                                dialog.wait_for()
                                if in_flight:
                                    with page.expect_request(lambda r: r.method == method and "/api/workbench/alpha/files" in r.url):
                                        dialog.get_by_role("button", name=confirm, exact=True).click()
                                open_node("beta")
                                try:
                                    dialog.wait_for(state="hidden", timeout=900)
                                except PlaywrightTimeout:
                                    self.fail(f"乙节点已显示，甲节点的{action}确认框仍可操作")
                                if in_flight:
                                    new_dialog = open_action()
                                    self.assertTrue(new_dialog.get_by_role("button", name=confirm, exact=True).is_enabled())
                                    with page.expect_response(lambda r: r.request.method == method and "/api/workbench/alpha/files" in r.url):
                                        held[0].fulfill(json={"ok": True, "message": "甲节点的操作完成"})
                                    page.evaluate("new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))")
                                    self.assertTrue(new_dialog.is_visible(), "旧回执关闭了乙节点刚打开的确认框")
                                self.assertEqual(changes, [method] if in_flight else [], "切换节点意外发送了文件修改请求")
                                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                            finally:
                                page.close()
                finally:
                    context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
