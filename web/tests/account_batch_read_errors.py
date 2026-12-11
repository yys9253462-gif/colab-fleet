"""使用真实演练批次核对读取失败、重试以及切换账号的显示。"""

import sys
import unittest

from playwright.sync_api import TimeoutError as BrowserTimeout

from browser_simulation import login, simulation


class AccountBatchReadErrorTest(unittest.TestCase):
    def test_read_failure_and_account_switch(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            ids = []
            for i, name in enumerate(("批次甲", "批次乙", "未记账账号")):
                created = api.post("/api/accounts", headers=headers, data={
                    "alias": name, "email": f"batch-{i}@example.invalid", "tier": "pro",
                    "role": "compute", "cu_balance": 0,
                })
                self.assertTrue(created.ok, "演练账号创建失败")
                account = created.json()["id"]
                ids.append(account)
                if i == 2:
                    continue
                batch = api.post(f"/api/accounts/{account}/batches", headers=headers, data={
                    "granted_cu": 37 + i, "valid_days": 7, "note": name + "独立记录",
                })
                self.assertTrue(batch.ok, "演练批次创建失败")
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for cached in (False, True):
                        with self.subTest(width=width, cached=cached):
                            page = context.new_page()
                            try:
                                self.check_modal(page, origin, ids, cached)
                            finally:
                                page.close()
                finally:
                    context.close()

    def check_modal(self, page, origin, ids, cached):
        page.clock.install()
        blocked = set() if cached else {ids[0]}
        writes, errors = [], []
        page.on("pageerror", lambda err: errors.append(str(err)))
        page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)

        def handle(route):
            if route.request.method != "GET":
                writes.append(route.request.method)
                route.abort()
            elif route.request.url.split("/")[-2] in blocked:
                route.fulfill(status=503, json={"detail": "演练批次读取暂时不可用"})
            else:
                route.continue_()

        page.route("**/api/accounts/*/batches**", handle)
        page.goto(origin + "/#/accounts")
        dialog = page.get_by_role("dialog")
        alert = dialog.get_by_role("alert").filter(has_text="演练批次读取暂时不可用")
        empty = dialog.get_by_text("暂无算力批次记录", exact=True)

        def open_account(i):
            name = ("批次甲", "批次乙", "未记账账号")[i]
            page.locator(".nexus-card-hover").filter(has=page.get_by_text(name, exact=True)).get_by_role(
                "button", name="批次", exact=True).click()

        def close_modal():
            dialog.get_by_role("button", name="关闭弹窗", exact=True).click()
            dialog.wait_for(state="hidden")

        def retry(i):
            blocked.discard(ids[i])
            with page.expect_response(lambda r: r.url.endswith(f"/{ids[i]}/batches") and r.ok):
                alert.get_by_role("button", name="立即重试", exact=True).click()
            alert.wait_for(state="hidden")

        open_account(0)
        note_a = dialog.get_by_text("批次甲独立记录", exact=True)
        note_b = dialog.get_by_text("批次乙独立记录", exact=True)
        if cached:
            note_a.wait_for()
            close_modal()
            # 再打开时查询超过 15 秒的新鲜期，触发真正的后台刷新。
            page.clock.fast_forward(16_000)
            blocked.add(ids[0])
            with page.expect_response(lambda r: r.url.endswith(f"/{ids[0]}/batches") and r.status == 503):
                open_account(0)
            try:
                alert.wait_for(timeout=3500)
            except BrowserTimeout:
                self.fail("打开已缓存批次时刷新失败，页面没有提示")
            self.assertIn("上次", alert.inner_text())
            self.assertTrue(note_a.is_visible())
            self.assertFalse(empty.is_visible())
            self.assertTrue(dialog.get_by_text("1 笔", exact=True).is_visible())
        else:
            alert.or_(empty).first.wait_for(timeout=10000)
            self.assertFalse(empty.is_visible(), "首次读取失败时误报没有批次，并引导补录")
            self.assertFalse(dialog.get_by_text("0 笔", exact=True).is_visible(), "读取失败时误报有效批次为零")
            self.assertFalse(dialog.get_by_role("button", name="补录批次", exact=True).is_visible())
            self.assertFalse(dialog.get_by_role("button", name="去填写补录额度").is_visible())
            self.assertTrue(alert.is_visible())
        retry(0)
        note_a.wait_for()
        self.assertTrue(dialog.get_by_text("1 笔", exact=True).is_visible())
        self.assertTrue(dialog.get_by_text("37.0 / 37.0 计算单元", exact=True).is_visible())

        # 打开甲的删除确认后直接关窗。从乙读取失败到重试成功都不应沿用甲的记录或确认。
        dialog.get_by_role("button", name="删除", exact=True).click()
        dialog.get_by_role("button", name="确认删除？", exact=True).wait_for()
        close_modal()
        blocked.add(ids[1])
        open_account(1)
        alert.wait_for(timeout=5000)
        self.assertFalse(note_a.is_visible())
        self.assertFalse(empty.is_visible())
        retry(1)
        note_b.wait_for()
        self.assertFalse(note_a.is_visible())
        self.assertFalse(dialog.get_by_role("button", name="确认删除？", exact=True).is_visible())
        self.assertTrue(dialog.get_by_role("button", name="删除", exact=True).is_visible())
        close_modal()
        open_account(2)
        empty.wait_for()
        self.assertTrue(dialog.get_by_text("0 笔", exact=True).is_visible())
        self.assertTrue(dialog.get_by_role("button", name="补录批次", exact=True).is_visible())
        self.assertFalse(alert.is_visible())
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        self.assertFalse([e for e in errors if not e.startswith("Failed to load resource: the server responded with a status of 503")])
        self.assertEqual(writes, [])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
