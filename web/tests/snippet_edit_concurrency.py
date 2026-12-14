"""真实演练页面只编辑书签；两个窗口修改不同字段时不执行任何命令。"""
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path
from playwright.sync_api import expect
from browser_simulation import login, simulation


class SnippetEditConcurrencyTest(unittest.TestCase):
    def test_late_save_keeps_next_draft(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, api, headers, data):
                with closing(sqlite3.connect(Path(data) / "nexus_v2.db")) as db, db:
                    db.execute("""INSERT INTO pool_nodes(id,name,gpu_type,mode,created_at,updated_at,last_heartbeat_at)
                                  VALUES ('fixture','演练节点','T4','simulation',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""")
                created = api.post("/api/workbench/snippets", headers=headers, data={
                    "title":"等待保存", "command":"printf fixture", "description":"旧说明"})
                self.assertTrue(created.ok)
                path = "/api/workbench/snippets/" + created.json()["id"]
                ctx = login(browser, width, origin, password)
                try:
                    page = ctx.new_page()
                    page.goto(origin + "/#/workbench")
                    library = page.locator("section").filter(has=page.get_by_role("heading", name="常用命令书签库"))
                    library.get_by_placeholder("搜索书签标题或命令...").fill("等待保存")
                    library.get_by_title("编辑书签", exact=True).click()
                    dialog = page.get_by_role("dialog", name="编辑命令书签")
                    dialog.get_by_placeholder("简述命令用途，便于后续检索").fill("已保存至旧书签")
                    held, refresh = [], []
                    list_url = origin + "/api/workbench/snippets"
                    page.route("**" + path, lambda route: held.append(route))
                    page.route(list_url, lambda route: refresh.append(route))
                    with page.expect_request(lambda r: r.url.endswith(path) and r.method == "PATCH"):
                        dialog.get_by_role("button", name="保存书签").click()
                    # 保存期间不能关闭或重复提交，响应后的列表刷新仍可能迟于下一份草稿。
                    expect(dialog.get_by_role("button", name="取消", exact=True)).to_be_disabled()
                    expect(dialog.get_by_role("button", name="保存中...", exact=True)).to_be_disabled()
                    page.keyboard.press("Escape")
                    expect(dialog).to_be_visible()
                    self.assertEqual(len(held), 1)
                    self.assertEqual(held[0].request.post_data_json, {"description": "已保存至旧书签", "expected_updated_at": created.json()["updated_at"]})
                    with page.expect_request(list_url), page.expect_response(
                            lambda r: r.url.endswith(path) and r.request.method == "PATCH") as response:
                        held[0].continue_()
                    self.assertTrue(response.value.ok)
                    expect(dialog).to_be_hidden()
                    library.get_by_role("button", name="新建", exact=True).click()
                    draft = page.get_by_role("dialog", name="新建命令书签")
                    field = draft.get_by_placeholder("例如：查看显卡显存与进程占用")
                    expect(field).to_have_value("")
                    field.fill("下一份尚未提交的草稿")
                    self.assertEqual(len(refresh), 1)
                    self.assertEqual(refresh[0].request.method, "GET")
                    with page.expect_response(list_url) as updated:
                        refresh[0].continue_()
                    self.assertTrue(updated.value.ok)
                    expect(library.get_by_text("已保存至旧书签", exact=True)).to_have_count(1)
                    expect(draft.get_by_role("button", name="保存书签")).to_be_enabled(timeout=2000)
                    expect(field).to_have_value("下一份尚未提交的草稿")
                    saved = api.get("/api/workbench/snippets", headers=headers).json()["items"]
                    self.assertEqual(next(s for s in saved if s["id"] == created.json()["id"])["description"], "已保存至旧书签")
                finally:
                    ctx.close()

    def test_independent_edits_preserve_both_fields(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, api, headers, data):
                with closing(sqlite3.connect(Path(data) / "nexus_v2.db")) as db, db:
                    db.execute("""INSERT INTO pool_nodes(id,name,gpu_type,mode,created_at,updated_at,last_heartbeat_at)
                                  VALUES ('fixture','演练节点','T4','simulation',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""")
                created = api.post("/api/workbench/snippets", headers=headers, data={
                    "title": "演练旧书签", "category": "general", "command": "printf fixture", "description": "原说明"})
                self.assertTrue(created.ok)
                path = "/api/workbench/snippets/" + created.json()["id"]
                ctx = login(browser, width, origin, password)
                try:
                    first, second = ctx.new_page(), ctx.new_page()
                    errors, executions = [], []
                    for page in (first, second):
                        page.on("pageerror", lambda e: errors.append(str(e)))
                        page.on("request", lambda r: executions.append(r.method)
                                if r.method == "POST" and "/exec" in r.url else None)
                        page.goto(origin + "/#/workbench")
                        page.get_by_placeholder("搜索书签标题或命令...").fill("演练旧书签")
                        page.get_by_title("编辑书签", exact=True).click()
                    a, b = first.get_by_role("dialog", name="编辑命令书签"), second.get_by_role("dialog", name="编辑命令书签")
                    a.get_by_placeholder("例如：查看显卡显存与进程占用").fill("演练新标题")
                    b.get_by_placeholder("简述命令用途，便于后续检索").fill("仅调整说明")
                    with first.expect_response(lambda r: r.request.method == "PATCH" and r.url.endswith(path)) as title:
                        a.get_by_role("button", name="保存书签").click()
                    self.assertTrue(title.value.ok)
                    with second.expect_response(lambda r: r.request.method == "PATCH" and r.url.endswith(path)) as note:
                        b.get_by_role("button", name="保存书签").click()
                    self.assertTrue(note.value.ok)
                    saved = note.value.json()
                    self.assertEqual((saved["title"], saved["description"]), ("演练新标题", "仅调整说明"))
                    self.assertEqual(title.value.request.post_data_json, {"title": "演练新标题", "expected_updated_at": created.json()["updated_at"]})
                    self.assertEqual(note.value.request.post_data_json, {"description": "仅调整说明", "expected_updated_at": title.value.json()["updated_at"]})
                    second.reload()
                    second.get_by_placeholder("搜索书签标题或命令...").fill("演练新标题")
                    second.get_by_title("编辑书签", exact=True).click()
                    expect(b.get_by_placeholder("简述命令用途，便于后续检索")).to_have_value("仅调整说明")
                    b.get_by_placeholder("简述命令用途，便于后续检索").fill("")
                    with second.expect_response(lambda r: r.request.method == "PATCH" and r.url.endswith(path)) as cleared:
                        b.get_by_role("button", name="保存书签").click()
                    self.assertTrue(cleared.value.ok)
                    self.assertEqual(cleared.value.request.post_data_json, {"description": "", "expected_updated_at": saved["updated_at"]})
                    self.assertEqual(cleared.value.json()["description"], "")
                    self.assertEqual(executions, [])
                    self.assertEqual(errors, [])
                    self.assertTrue(second.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                finally:
                    ctx.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
