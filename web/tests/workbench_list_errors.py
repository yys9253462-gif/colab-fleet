"""工作台历史和书签的首次失败、重试及刷新失败后的已加载记录。"""
import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


class WorkbenchListsTest(unittest.TestCase):
    def test_list_failures_and_retry(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            created = api.post("/api/accounts", headers=headers, data={
                "alias": "测试", "email": "wb@example.invalid", "cu_balance": 100,
            })
            self.assertTrue(created.ok)
            started = api.post("/api/racer/start", headers=headers, data={
                "account_ids": [created.json()["id"]], "gpu_priority": ["T4-16GB"],
                "max_attempts": 1, "execute_sync": True,
            })
            self.assertTrue(started.ok)
            node_id = started.json()["winner_node_id"]
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        self.verify(context, origin, node_id)
                    finally:
                        context.close()

    def verify(self, context, origin, node_id):
        page = context.new_page()
        failing = {"history": True, "snippets": True}
        rows = {
            "history": {"id": "rec", "code": "printf workbench-list", "language": "bash", "duration_ms": 25,
                        "exit_code": 0, "created_at": "2026-12-11T00:00:00Z"},
            "snippets": {"id": "fixture", "title": "验收书签", "command": "pwd", "category": "general",
                         "description": "测试", "created_at": "2026-12-11T00:00:00Z"},
        }

        def reply(route, kind):
            if failing[kind]:
                route.fulfill(status=503, json={"detail": "暂时无法读取"})
            else:
                route.fulfill(json={"items": [rows[kind]], "total": 1})

        page.route(origin + "/api/workbench/snippets", lambda r: reply(r, "snippets"))
        page.route(re.compile(re.escape(origin + "/api/workbench/" + node_id + "/exec/history") + r"(?:\?.*)?$"),
                   lambda r: reply(r, "history"))
        page.goto(origin + "/#/workbench?nodeId=" + node_id)
        errors = {kind: page.get_by_role("alert").filter(has_text=label) for kind, label in (
            ("history", "执行历史加载失败"), ("snippets", "命令书签加载失败"),
        )}
        for banner in errors.values():
            expect(banner).to_be_visible(timeout=7000)
        expect(page.get_by_text("当前节点尚无历史执行记录", exact=False)).to_have_count(0)
        expect(page.get_by_text("暂无命令书签", exact=True)).to_have_count(0)
        for kind, value in (("history", "printf workbench-list"), ("snippets", "验收书签")):
            failing[kind] = False
            errors[kind].get_by_role("button", name="立即重试").click()
            expect(page.get_by_text(value, exact=True)).to_be_visible()
            expect(errors[kind]).to_have_count(0)
        failing["history"] = True
        page.get_by_role("button", name="刷新记录", exact=True).click()
        expect(errors["history"]).to_be_visible(timeout=7000)
        expect(page.get_by_text("printf workbench-list", exact=True)).to_be_visible()
        expect(page.get_by_text("验收书签", exact=True)).to_be_visible()
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
