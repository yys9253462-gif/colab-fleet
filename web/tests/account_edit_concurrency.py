"""两个标签分别编辑同一账号，核对按字段保存以及显式清空。"""

import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


class AccountEditConcurrencyTest(unittest.TestCase):
    def test_note_update_keeps_other_tabs_freeze_and_alias(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, api, headers, _):
                created = api.post("/api/accounts", headers=headers, data={
                    "alias": "原账号", "email": "two-tabs@example.invalid", "note": "原备注", "cu_balance": 10})
                self.assertTrue(created.ok)
                update = "/api/accounts/" + created.json()["id"]
                context = login(browser, width, origin, password)
                try:
                    pages = [context.new_page(), context.new_page()]
                    errors = []
                    for page in pages:
                        page.on("pageerror", lambda e: errors.append(str(e)))
                        page.goto(origin + "/#/accounts")
                        page.get_by_role("button", name="编辑", exact=True).click()
                    first, second = pages
                    modal = first.get_by_role("dialog")
                    modal.get_by_placeholder("例如：主力 Pro 账号 A1").fill("新别名")
                    modal.locator("select").filter(has=first.locator('option[value="frozen"]')).select_option("frozen")
                    with first.expect_response(lambda r: r.url.endswith(update) and r.request.method == "PATCH") as changed:
                        modal.get_by_role("button", name="保存账号").click()
                    self.assertTrue(changed.value.ok)
                    modal = second.get_by_role("dialog")
                    modal.get_by_placeholder("例如：主用于高显存模型推理").fill("新备注")
                    with second.expect_response(lambda r: r.url.endswith(update) and r.request.method == "PATCH") as noted:
                        modal.get_by_role("button", name="保存账号").click()
                    self.assertTrue(noted.value.ok)
                    saved = noted.value.json()
                    self.assertEqual((saved["alias"], saved["status"], saved["note"]), ("新别名", "frozen", "新备注"))
                    self.assertEqual(changed.value.request.post_data_json, {"alias": "新别名", "status": "frozen"})
                    self.assertEqual(noted.value.request.post_data_json, {"note": "新备注"})
                    second.reload()
                    second.get_by_role("button", name="编辑", exact=True).click()
                    expect(modal.get_by_placeholder("例如：主力 Pro 账号 A1")).to_have_value("新别名")
                    note = modal.get_by_placeholder("例如：主用于高显存模型推理")
                    expect(note).to_have_value("新备注")
                    note.fill("")
                    with second.expect_response(lambda r: r.url.endswith(update) and r.request.method == "PATCH") as cleared:
                        modal.get_by_role("button", name="保存账号").click()
                    self.assertTrue(cleared.value.ok)
                    self.assertEqual(cleared.value.request.post_data_json, {"note": ""})
                    self.assertEqual(cleared.value.json().get("note", ""), "")
                    expect(modal).to_have_count(0)
                    second.get_by_role("button", name="编辑", exact=True).click()
                    writes = []
                    second.on("request", lambda r: writes.append(r.method)
                              if r.method == "PATCH" and r.url.endswith(update) else None)
                    modal.get_by_role("button", name="保存账号").click()
                    expect(second.get_by_test_id("nexus-toast-stack")).to_contain_text("账号信息没有变化")
                    self.assertEqual(writes, [])
                    self.assertTrue(second.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                    self.assertEqual(errors, [])
                finally:
                    context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
