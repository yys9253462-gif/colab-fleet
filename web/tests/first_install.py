"""真实模式首次设置口令、安装终端抢先设密与首次接入账号的浏览器回归。"""

import secrets
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import empty_service


class FirstInstallTest(unittest.TestCase):
    def test_first_password_constraints(self):
        with empty_service(BINARY, "live") as (origin, browser, *_):
            page = browser.new_page()
            page.goto(origin)
            submit = page.get_by_role("button", name="保存并进入控制台")
            posts = []
            page.on("request", lambda req: posts.append(req.method) if req.url.endswith("/api/auth/setup") else None)
            for value in ("    abc123    ", "长" * 129):
                with self.subTest(length=len(value)):
                    start = len(posts)
                    page.locator("#admin-password").fill(value)
                    page.locator("#confirm-password").fill(value)
                    submit.click()
                    expect(page.get_by_role("alert")).to_be_visible()
                    self.assertEqual(len(posts), start, "不符合规则的口令应在提交前得到提示")
                    expect(page.locator("#admin-password")).to_be_focused()
            # 服务端按 Unicode 字符而非 UTF-16 编码单元计数，合规口令的首尾空白应保留。
            start = len(posts)
            valid = " " + "🪐" * 126 + " "
            page.locator("#admin-password").fill(valid)
            page.locator("#confirm-password").fill(valid)
            submit.click()
            page.wait_for_url("**/#/dashboard")
            self.assertEqual(posts[start:], ["POST"])
            self.assertTrue(page.request.post(origin + "/api/auth/login", data={"password": valid}).ok)


    def test_setup_completed_in_another_window(self):
        with empty_service(BINARY, "live") as (origin, browser, api, _):
            page = browser.new_page(viewport={"width": 390, "height": 844})
            page.goto(origin + "/#/accounts")
            page.locator("#confirm-password").wait_for()
            password = secrets.token_urlsafe(18)
            self.assertTrue(api.post("/api/auth/setup", data={"password": password}).ok)
            attempted = secrets.token_urlsafe(20)
            page.locator("#admin-password").fill(attempted)
            page.locator("#confirm-password").fill(attempted)
            page.get_by_role("button", name="保存并进入控制台").click()
            expect(page.get_by_role("button", name="进入控制台", exact=True)).to_be_visible(timeout=5000)
            expect(page.locator("#admin-password")).to_have_value("")
            page.locator("#admin-password").fill(password)
            page.get_by_role("button", name="进入控制台", exact=True).click()
            page.wait_for_url("**/#/accounts")

    def test_first_colab_account(self):
        for width in (1440, 390):
            with self.subTest(width=width), empty_service(BINARY, "live") as (origin, browser, *_):
                page = browser.new_page(viewport={"width": width, "height": 900})
                errors = []
                page.on("pageerror", lambda err: errors.append(str(err)))
                page.goto(origin)
                password = secrets.token_urlsafe(18)
                page.locator("#admin-password").fill(password)
                page.locator("#confirm-password").fill(password)
                page.get_by_role("button", name="保存并进入控制台").click()
                page.wait_for_url("**/#/dashboard")
                new_account = page.get_by_test_id("quickstart-checklist").get_by_role("button", name="去接入账号")
                new_account.first.click()
                dialog = page.get_by_role("dialog", name="Colab CLI 原生授权")
                expect(dialog).to_be_visible(timeout=5000)
                expect(dialog.get_by_role("textbox", name="账号别名")).to_be_visible()
                self.assertFalse(dialog.get_by_role("button", name="获取谷歌官方授权链接").is_enabled())
                page.keyboard.press("Escape")
                expect(dialog).to_have_count(0)
                page.reload()
                expect(page.get_by_role("heading", name="接入算力账号")).to_be_visible()
                expect(dialog).to_have_count(0)
                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= window.innerWidth"))
                expect(page.get_by_text("手动建档（演练）", exact=True)).to_have_count(0)
                self.assertEqual(errors, [])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
