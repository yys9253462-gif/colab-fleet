"""多标签页重新登录后，迟到的旧会话响应不能使新登录失效。"""
import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


class SessionReplacementTest(unittest.TestCase):
    def test_late_signed_out_status_keeps_new_login(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            context = browser.new_context(viewport={"width": 1440, "height": 900})
            try:
                previous = context.new_page()
                pending = []
                status = origin + "/api/auth/status"
                previous.route(status, lambda route: pending.append(route), times=1)
                with previous.expect_request(lambda req: req.url == status):
                    previous.goto(origin + "/#/accounts")
                signed_out = pending[0].fetch()
                self.assertFalse(signed_out.json()["authenticated"])
                current = context.new_page()
                current.goto(origin + "/#/accounts")
                self.sign_in(current, password)
                with previous.expect_response(lambda res: res.url == status):
                    pending[0].fulfill(response=signed_out)
                expect(previous.get_by_role("heading", name="接入算力账号", exact=True)).to_be_visible()
                self.check_new_login(current, origin)
            finally:
                context.close()

    def test_late_logout_response_keeps_new_login(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            context = login(browser, 1440, origin, password)
            try:
                previous = context.new_page()
                current = context.new_page()
                previous.goto(origin + "/#/accounts")
                current.goto(origin + "/#/accounts")
                expect(current.get_by_role("heading", name="接入算力账号", exact=True)).to_be_visible()
                pending = []
                logout = origin + "/api/auth/logout"
                previous.route(logout, lambda route: pending.append(route), times=1)
                with previous.expect_request(lambda req: req.url == logout):
                    previous.get_by_role("button", name="退出登录", exact=True).click()
                old_result = pending[0].fetch()
                self.assertTrue(old_result.ok)
                current.get_by_role("button", name="退出登录", exact=True).click()
                self.sign_in(current, password)
                with previous.expect_response(lambda res: res.url == logout):
                    pending[0].fulfill(response=old_result)
                previous.evaluate("() => new Promise(requestAnimationFrame)")
                self.check_new_login(current, origin)
            finally:
                context.close()

    def sign_in(self, page, password):
        password_box = page.locator('input[autocomplete="current-password"]')
        expect(password_box).to_be_visible()
        password_box.fill(password)
        page.get_by_role("button", name="进入控制台", exact=True).click()
        expect(password_box).to_have_count(0)

    def check_new_login(self, page, origin):
        page.goto(origin + "/#/accounts")
        page.reload()
        expect(page).to_have_url(re.compile(r"/#/accounts$"))
        expect(page.get_by_role("heading", name="接入算力账号", exact=True)).to_be_visible()

    def test_late_device_list_response_keeps_new_login(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, *_):
                context = login(browser, width, origin, password)
                try:
                    previous = context.new_page()
                    pending = []
                    devices = origin + "/api/auth/sessions"
                    # 只延迟旧会话的首次请求，新会话应重新读取设备列表。
                    previous.route(devices, lambda route: pending.append(route), times=1)
                    with previous.expect_request(lambda req: req.url == devices):
                        previous.goto(origin + "/#/settings?tab=security")
                    expect(previous.get_by_role("tab", name="口令与会话")).to_have_attribute("aria-selected", "true")

                    current = context.new_page()
                    current.goto(origin + "/#/accounts")
                    if width < 640:
                        current.get_by_role("button", name=re.compile("更多|打开导航")).last.click()
                    current.get_by_role("button", name="退出登录", exact=True).click()
                    with previous.expect_response(lambda r: r.url == devices and r.ok):
                        self.sign_in(current, password)
                    self.assertEqual(len(pending), 1)
                    old_result = pending[0].fetch()
                    self.assertEqual(old_result.status, 401)
                    with previous.expect_response(lambda res: res.url == devices and res.status == 401):
                        pending[0].fulfill(response=old_result)
                    # 让旧页面处理返回的 HTTP 状态，再通过真正的受保护页面验证新会话。
                    previous.evaluate("() => new Promise(requestAnimationFrame)")
                    expect(previous.get_by_role("tab", name="口令与会话")).to_have_attribute("aria-selected", "true")
                    self.check_new_login(current, origin)
                finally:
                    context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
