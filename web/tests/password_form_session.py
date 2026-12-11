"""已登录用户填错当前口令后，可以留在表单修正并保存。"""

import re
import secrets
import sys
import unittest

from playwright.sync_api import TimeoutError as PlaywrightTimeout

from browser_simulation import login, simulation


class PasswordFormSessionTest(unittest.TestCase):
    def test_typo_can_be_corrected_in_current_session(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, _, _, _):
                context = login(browser, width, origin, password)
                try:
                    page = context.new_page()
                    page.goto(origin + "/#/settings?tab=security")
                    section = page.locator("section").filter(has=page.get_by_role("heading", name="修改管理员口令", exact=True)).last
                    current = section.locator('input[autocomplete="current-password"]')
                    new = section.locator('input[autocomplete="new-password"]')
                    current.fill(password + "x")
                    replacement = secrets.token_urlsafe(18)
                    new.nth(0).fill(replacement)
                    new.nth(1).fill(replacement)
                    submit = section.get_by_role("button", name="确认更新口令")
                    path = "/api/auth/change-password"
                    with page.expect_response(lambda r: r.url.endswith(path)) as first:
                        submit.click()
                    # 仅记录可公开的状态和页面位置，不把填入的口令带进失败日志。
                    try:
                        section.get_by_text(re.compile("口令不正确|口令错误|当前口令有误")).first.wait_for(timeout=1500)
                    except PlaywrightTimeout:
                        self.fail(f"表单无法就地修正，HTTP {first.value.status}，设置页仍可见={section.is_visible()}")
                    self.assertEqual(first.value.status, 400)
                    current.fill(password)
                    with page.expect_response(lambda r: r.url.endswith(path)) as corrected:
                        submit.click()
                    self.assertTrue(corrected.value.ok)
                    page.reload()
                    page.get_by_role("tab", name="口令与会话").wait_for()
                    self.assertTrue(section.is_visible())
                    self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                finally:
                    context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
