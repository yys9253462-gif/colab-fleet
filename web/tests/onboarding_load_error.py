"""首次读取引导失败时保留用户已保存的关闭状态。"""

import sys
import unittest

from playwright.sync_api import TimeoutError as PlaywrightTimeout

from browser_simulation import login, simulation


class OnboardingLoadTest(unittest.TestCase):
    def test_failed_read_does_not_show_new_checklist(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            path = "/api/settings/onboarding"
            saved = api.patch(origin + path, headers=headers, data={"dismissed": True, "current_step": 3})
            self.assertTrue(saved.ok)
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.route("**" + path, lambda r: r.fulfill(status=503, json={"detail": "引导进度暂时不可读"}))
                        with page.expect_response(lambda r: r.url.endswith(path) and r.status == 503):
                            page.goto(origin + "/#/dashboard")
                        banner = page.get_by_role("alert").filter(has_text="新手引导读取失败")
                        try:
                            banner.wait_for(timeout=3000)
                        except PlaywrightTimeout:
                            count = page.get_by_test_id("quickstart-checklist").count()
                            self.fail(f"进度读取失败后没有提示；曾经关闭的引导清单实际显示 {count} 份")
                        self.assertEqual(page.get_by_test_id("quickstart-checklist").count(), 0)
                        page.unroute("**" + path)
                        with page.expect_response(lambda r: r.url.endswith(path) and r.status == 200):
                            banner.get_by_role("button", name="立即重试").click()
                        banner.wait_for(state="detached")
                        self.assertEqual(page.get_by_test_id("quickstart-checklist").count(), 0)
                        self.assertTrue(api.get(origin + path, headers=headers).json()["dismissed"])
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                    finally:
                        context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
