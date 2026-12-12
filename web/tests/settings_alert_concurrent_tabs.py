"""两个管理标签从同一组演练通道开始修改，核对冲突、重试及最终落库。"""
import re
import sys
import unittest
from pathlib import Path

from browser_simulation import login, simulation


class AlertConcurrentTabsTest(unittest.TestCase):
    def test_old_tab_preserves_other_changes(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            for width in (1440, 390):
                for case in ("两个通道分别改名", "只切换乙的启用", "后台刷新后删除已改名通道", "只删除乙", "编辑的乙已被移除",
                             "同通道仅改勾选", "后台刷新后同通道勾选", "迟到冲突与新弹窗"):
                    with self.subTest(width=width, case=case):
                        rows = [dict(id=identifier, name=name, channel="generic", enabled=False,
                                     events=["fixture_never_dispatched"], url=f"https://example.invalid/fixture/{identifier}")
                                for identifier, name in (("channel-a", "演练甲"), ("channel-b", "演练乙"))]
                        result = api.patch("/api/settings", headers=headers, data={"webhooks": rows})
                        self.assertTrue(result.ok)
                        context = login(browser, width, origin, password)
                        try:
                            self.run_tabs(context, origin, api, headers, case)
                        finally:
                            context.close()
        self.assertFalse(Path(data).exists())

    def run_tabs(self, context, origin, api, headers, case):
        route = origin + "/api/settings"
        unexpected, errors = [], []

        def block_delivery(intercept):
            unexpected.append("外部派发")
            intercept.abort()

        context.route(route + "/webhooks/test", block_delivery)
        context.route("https://example.invalid/**", block_delivery)
        pages = [context.new_page(), context.new_page()]
        first, old = pages
        for page in pages:
            page.set_default_timeout(5000)
            page.on("pageerror", lambda error: errors.append(str(error)))
            page.goto(origin + "/#/settings?tab=alerts")
            page.get_by_text("演练乙", exact=True).wait_for()

        def card(page, name):
            return page.get_by_text(name, exact=True).locator("../../..")

        def edit(page, target, new_name):
            card(page, target).get_by_role("button", name="编辑", exact=True).click()
            page.get_by_role("dialog").get_by_label("通道名称", exact=True).fill(new_name)

        def prepare_delete(page):
            card(page, "演练乙").get_by_role("button", name="删除该告警通道", exact=True).click()
            dialog = page.get_by_role("dialog")
            if dialog.get_by_role("checkbox").count():
                dialog.get_by_role("checkbox").check()

        def submit(page, action):
            with page.expect_response(lambda r: r.url == route and r.request.method == "PATCH") as written:
                action.click()
            return written.value.status

        def snapshot():
            settings = api.get("/api/settings", headers=headers)
            self.assertTrue(settings.ok)
            return {r["id"]: (r["name"], r["enabled"]) for r in settings.json()["webhooks"]}

        old_edits_name = case in ("两个通道分别改名", "编辑的乙已被移除", "迟到冲突与新弹窗")
        same_channel = case in ("同通道仅改勾选", "后台刷新后同通道勾选")
        stale_delete = case == "后台刷新后删除已改名通道"
        if old_edits_name:
            edit(old, "演练乙", "乙的新名字")
        elif same_channel:
            card(old, "演练乙").get_by_role("button", name="编辑", exact=True).click()
            old.get_by_role("dialog").get_by_role("checkbox").check()
        elif case == "只删除乙" or stale_delete:
            prepare_delete(old)

        if case == "编辑的乙已被移除":
            prepare_delete(first)
            action = first.get_by_role("button", name="确认删除", exact=True)
        else:
            same_target = same_channel or stale_delete
            edit(first, "演练乙" if same_target else "演练甲", "乙的新名字" if same_target else "甲的新名字")
            action = first.get_by_role("button", name="更新通道", exact=True)
        self.assertEqual(submit(first, action), 200)
        first.get_by_role("dialog").wait_for(state="hidden")
        current = snapshot()

        def old_action():
            if case == "只切换乙的启用":
                return card(old, "演练乙").get_by_role("button", name="启用", exact=True)
            if case == "只删除乙" or stale_delete:
                return old.get_by_role("button", name="确认删除", exact=True)
            return old.get_by_role("button", name="更新通道", exact=True)

        if case == "后台刷新后同通道勾选" or stale_delete:
            old.clock.install()
            old.clock.fast_forward(65_000)
            with old.expect_response(lambda r: r.url == route and r.request.method == "GET") as latest:
                old.evaluate("window.dispatchEvent(new Event('visibilitychange'))")
            if stale_delete:
                # 弹窗仍展示旧对象，但后台已拿到同一编号的新通道和最新修订号。
                old.get_by_text("乙的新名字", exact=True).first.wait_for(state="attached")
                dialog = old.get_by_role("dialog")
                self.assertIn("演练乙", dialog.inner_text())
                writes = []
                old.on("request", lambda r: writes.append(True) if r.url == route and r.method == "PATCH" else None)
                old_action().click()
                old.wait_for_function("""() => {
                    const box = document.querySelector('[role="dialog"]');
                    return !box || !box.offsetHeight || box.innerText.includes('乙的新名字');
                }""")
                self.assertEqual(snapshot(), current, "旧确认框使用新修订号直接删除了其他标签改名后的通道")
                self.assertFalse(writes, "发现版本发生变化时应先核对，不能直接改写")
                self.assertIn("乙的新名字", dialog.inner_text())
                self.assertRegex(dialog.inner_text(), "核对|再次确认")
                self.assertEqual(submit(old, old_action()), 200)
                self.assertEqual(len(writes), 1)
                self.assertEqual(snapshot(), {"channel-a": ("演练甲", False)})
                self.assertFalse(errors or unexpected)
                self.assertTrue(old.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                return
            with old.expect_request(lambda r: r.url == route and r.method == "PATCH") as sent:
                self.assertEqual(submit(old, old_action()), 200)
            self.assertEqual(snapshot(), {"channel-a": ("演练甲", False), "channel-b": ("乙的新名字", True)},
                             "保存时把未编辑的旧通道名写回了已刷新的列表")
            self.assertTrue(latest.value.json().get("webhooks_revision"))
            self.assertEqual(sent.value.post_data_json.get("expected_webhooks_revision"), latest.value.json()["webhooks_revision"])
            self.assertFalse(errors or unexpected)
            return
        if case == "迟到冲突与新弹窗":
            held = []
            def hold(r):
                if r.request.method == "PATCH" and not held:
                    held.append(r)
                else:
                    r.continue_()
            old.route(route, hold)
            with old.expect_request(lambda r: r.url == route and r.method == "PATCH"):
                old_action().click()
            dialog = old.get_by_role("dialog")
            dialog.get_by_role("button", name="取消", exact=True).click()
            dialog.wait_for(state="hidden")
            old.get_by_role("button", name="新增告警通道").click()
            dialog.get_by_label("通道名称", exact=True).fill("新通道草稿")
            dialog.locator('input[type="url"]').fill("https://example.invalid/fixture/new")
            dialog.get_by_role("checkbox").uncheck()
            with old.expect_response(lambda r: r.url == route and r.request.method == "PATCH") as late:
                held[0].continue_()
            self.assertEqual(late.value.status, 409)
            self.assertEqual(dialog.get_by_label("通道名称", exact=True).input_value(), "新通道草稿")
            self.assertFalse(dialog.get_by_role("alert").is_visible(), "迟到的旧冲突写进了新弹窗")
            self.assertEqual(submit(old, dialog.locator('button[type="submit"]')), 200)
            values = sorted(snapshot().values())
            self.assertEqual(values, sorted([("甲的新名字", False), ("演练乙", False), ("新通道草稿", False)]))
            self.assertFalse(errors or unexpected)
            return
        status = submit(old, old_action())
        after_conflict = snapshot()
        self.assertIn(status, (409, 412), "旧标签未收到版本冲突；" +
                      ("原通道清单已被改写" if after_conflict != current else "原通道清单仍在"))
        self.assertEqual(after_conflict, current, "返回冲突时仍写入了过时的列表")
        old.locator('[role="alert"], [aria-live="polite"]').filter(
            has_text=re.compile("冲突|变化|变更|最新|刷新|其他标签|其他管理")).first.wait_for()
        if case in ("两个通道分别改名", "编辑的乙已被移除"):
            self.assertEqual(old.get_by_role("dialog").get_by_label("通道名称", exact=True).input_value(), "乙的新名字")
        if case == "编辑的乙已被移除":
            # 目标已不存在，用户仍应能复制草稿，不能把乙当成新增或改写甲。
            old.get_by_role("dialog").get_by_role("alert").wait_for()
            if old_action().is_enabled():
                old_action().click()
            self.assertEqual(snapshot(), {"channel-a": ("演练甲", False)})
        else:
            if case == "只删除乙" and not old.get_by_role("dialog").is_visible():
                prepare_delete(old)
            self.assertEqual(submit(old, old_action()), 200)
            expected = {"channel-a": ("演练甲" if same_channel else "甲的新名字", False)}
            if case != "只删除乙":
                expected["channel-b"] = ("乙的新名字" if case == "两个通道分别改名" or same_channel else "演练乙",
                                         case == "只切换乙的启用" or same_channel)
            self.assertEqual(snapshot(), expected)
        old.reload()
        for name, _ in snapshot().values():
            old.get_by_text(name, exact=True).wait_for()
        self.assertFalse(errors or unexpected)
        self.assertTrue(old.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
