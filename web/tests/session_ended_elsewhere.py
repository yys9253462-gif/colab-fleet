"""仅使用同一测试管理员的两台正常登录设备检查已退出和服务器失败的反馈。"""
import re
import sys
import unittest

from playwright.sync_api import expect
from browser_simulation import login, simulation


class SessionEndedElsewhereTest(unittest.TestCase):
    def test_revoke_after_other_device_logs_out(self):
        for width in (1440, 390):
            for case in ("已退出", "服务器失败", "未确认的404"):
                with self.subTest(width=width, case=case), simulation(BINARY) as (origin, password, browser, api, headers, _):
                    first = login(browser, width, origin, password)
                    second = login(browser, 1440, origin, password)
                    try:
                        # 初始化口令的测试会话先正常退出，只保留两台真实浏览器设备。
                        self.assertTrue(api.post("/api/auth/logout", headers=headers).ok)
                        a, b = first.new_page(), second.new_page()
                        errors = []
                        a.on("pageerror", lambda e: errors.append(str(e)))
                        a.goto(origin + "/#/settings?tab=security")
                        b.goto(origin + "/#/accounts")
                        panel = a.locator("section").filter(has=a.get_by_role("heading", name="活跃管理会话"))
                        expect(panel.get_by_text("2 台设备", exact=True)).to_be_visible()
                        panel.get_by_role("button", name="吊销此设备", exact=True).click()
                        dialog = a.get_by_role("dialog", name="确认吊销指定设备会话")
                        confirm = dialog.get_by_role("button", name="确认吊销", exact=True)
                        if case == "已退出":
                            with b.expect_response(lambda r: r.url.endswith("/api/auth/logout")) as leaving:
                                b.get_by_role("button", name="退出登录", exact=True).click()
                            self.assertTrue(leaving.value.ok)
                        else:
                            status = 500 if case == "服务器失败" else 404
                            def failed(route):
                                route.fulfill(status=status, json={"detail": "测试：未能确认设备已退出"})
                            a.route("**/api/auth/sessions/*", failed)
                        def deletion(r):
                            return r.request.method == "DELETE" and "/api/auth/sessions/" in r.url
                        with a.expect_response(deletion) as attempted:
                            confirm.click()
                        self.assertEqual(attempted.value.status, 500 if case == "服务器失败" else 404)
                        if case != "已退出":
                            expect(confirm).to_be_enabled()
                            expect(panel.get_by_text("2 台设备", exact=True)).to_be_visible()
                            a.unroute("**/api/auth/sessions/*", failed)
                            with a.expect_response(deletion) as retried:
                                confirm.click()
                            self.assertTrue(retried.value.ok)
                        expect(dialog).to_have_count(0, timeout=2500)
                        expect(panel.get_by_text("1 台设备", exact=True)).to_be_visible()
                        expect(panel.get_by_role("button", name=re.compile("踢出其余设备"))).to_be_disabled()
                        if case == "已退出":
                            expect(a.get_by_test_id("nexus-toast-stack")).to_contain_text("会话已结束")
                        self.assertEqual(errors, [])
                        self.assertTrue(a.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                    finally:
                        first.close()
                        second.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
