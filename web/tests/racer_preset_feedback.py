"""保存的抢卡预设暂时读不到时可以直接重试并取回原方案。"""

import sys
import unittest

from playwright.sync_api import TimeoutError as PlaywrightTimeout, expect

from browser_simulation import login, simulation


class RacerPresetFeedbackTest(unittest.TestCase):
    def test_retry_saved_presets_after_read_error(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            route = "/api/racer/presets"
            saved = api.post(origin + route, headers=headers, data={"name": "已保存的测试预设", "gpu_tiers": ["T4"]})
            self.assertEqual(saved.status, 201)
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.route("**" + route, lambda r: r.fulfill(status=503, json={"detail": "演练存储暂时不可用"}))
                        with page.expect_response(lambda res: res.url.endswith(route) and res.status == 503):
                            page.goto(origin + "/#/racer")
                        banner = page.get_by_role("alert").filter(has_text="保存的策略预设读取失败")
                        try:
                            banner.wait_for(timeout=2000)
                        except PlaywrightTimeout:
                            self.fail("预设加载失败后没有提示，页面仅显示内置快捷场景")
                        page.unroute("**" + route)
                        with page.expect_response(lambda res: res.url.endswith(route) and res.status == 200):
                            banner.get_by_role("button", name="立即重试").click()
                        expect(banner).to_have_count(0)
                        expect(page.get_by_role("button", name="已保存的测试预设", exact=True)).to_be_visible()
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                    finally:
                        context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
