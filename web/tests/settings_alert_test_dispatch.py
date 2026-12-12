"""本机演练告警试发。通道列表和每个派发回执均由浏览器生成。"""
import re
import sys
import unittest
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


TEST_PATH = "/api/settings/webhooks/test"
NAMES = ("演练甲", "演练乙")


class AlertTestDispatch(unittest.TestCase):
    def test_independent_test_buttons(self):
        with simulation(BINARY) as (origin, password, browser, _, _, data):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("重复点击甲", "甲先返回未通过", "乙先返回请求错误"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check(page, origin, case)
                            finally:
                                page.close()
                finally:
                    context.close()
        self.assertFalse(Path(data).exists())

    def check(self, page, origin, case):
        page.set_default_timeout(5000)
        channels = [
            dict(id=f"fixture-{idx}", name=name, channel="generic", enabled=False,
                 url=f"{origin}/unused-target/{idx}")
            for idx, name in enumerate(NAMES)
        ]
        blocked, calls, errors = [], [], []
        pending = {}
        page.on("pageerror", lambda err: errors.append(str(err)))

        def intercept(route):
            req = route.request
            path = urlsplit(req.url).path
            if not req.url.startswith(origin + "/") or path.startswith("/unused-target/"):
                blocked.append("访问了模拟目标或外部地址")
                route.abort()
            elif path == "/api/settings" and req.method == "GET":
                route.fulfill(json={"webhooks": channels, "webhooks_revision": "fixture-revision"})
            elif path == TEST_PATH and req.method == "POST":
                body = req.post_data_json
                idx = next((i for i, ch in enumerate(channels) if ch["id"] == body.get("id")), None)
                if idx is None or any(body.get(k) != channels[idx][k] for k in ("name", "channel", "url")):
                    blocked.append("试发目标不匹配")
                    route.abort()
                    return
                calls.append(NAMES[idx])
                if idx in pending:
                    route.fulfill(json={"ok": False, "message": "演练重复请求"})
                else:
                    pending[idx] = route
            elif req.method != "GET" or path == TEST_PATH:
                blocked.append("未预期的写操作")
                route.abort()
            else:
                route.continue_()

        # 只有本机只读请求可以通过。试发请求不调用 continue_ 或 fetch。
        page.route("**/*", intercept)
        page.goto(origin + "/#/settings?tab=alerts")
        buttons = [page.get_by_text(name, exact=True).locator("../../..").get_by_role(
            "button", name=re.compile("^(测试|派发中)$")) for name in NAMES]
        toasts = page.get_by_test_id("nexus-toast-stack")

        def start(idx):
            with page.expect_request(lambda req: req.url == origin + TEST_PATH and req.method == "POST"):
                buttons[idx].click()
            expect(buttons[idx]).to_be_disabled()
            expect(buttons[idx]).to_have_text("派发中")
            self.assertIn(idx, pending)

        def reply(idx, result):
            if result == "错误":
                reason = NAMES[idx] + "模拟请求失败"
                pending.pop(idx).fulfill(status=400, json={"detail": reason})
                expect(toasts).to_contain_text(reason)
            else:
                ok = result == "成功"
                message = NAMES[idx] + ("模拟接收" if ok else "模拟拒绝")
                pending.pop(idx).fulfill(json={"ok": ok, "message": message, "status_code": 200 if ok else 503})
                expect(toasts).to_contain_text(message)
                expect(toasts).to_contain_text(f"「{NAMES[idx]}」测试" + ("派发成功" if ok else "未通过"))
            expect(buttons[idx]).to_be_enabled()
            expect(buttons[idx]).to_have_text("测试")

        def locked(idx):
            return buttons[idx].is_disabled() and buttons[idx].inner_text().strip() == "派发中"

        start(0)
        expect(buttons[1]).to_be_enabled()
        start(1)
        both_locked = locked(0) and locked(1)
        if case == "重复点击甲":
            # 原生 click 会遵守 disabled。旧版按钮提前解锁，实际多发一次 POST。
            buttons[0].evaluate("button => button.click()")
            reply(1, "成功")
            first_still_locked = locked(0)
            reply(0, "成功")
            self.assertEqual(calls, list(NAMES), "两个请求都在途时重复派发了甲")
            self.assertTrue(first_still_locked, "乙完成后，甲尚未收到回执")
        else:
            failed = 0 if case.startswith("甲") else 1
            other = 1 - failed
            reply(failed, "未通过" if failed == 0 else "错误")
            other_still_locked = locked(other)
            start(failed)
            retry_and_other_locked = locked(0) and locked(1)
            reply(other, "成功")
            retry_still_locked = locked(failed)
            reply(failed, "成功")
            self.assertEqual(calls, [*NAMES, NAMES[failed]])
            self.assertTrue(other_still_locked, "失败回执提前解锁另一条通道")
            self.assertTrue(retry_and_other_locked, "重试不应覆盖另一个在途状态")
            self.assertTrue(retry_still_locked, "迟到的成功回执提前解锁了正在重试的通道")
        self.assertTrue(both_locked, "同时派发时两个通道都应保持禁用")
        self.assertFalse(pending or blocked or errors, (list(pending), blocked, errors))
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
