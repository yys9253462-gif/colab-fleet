"""隔离浏览器验证抢卡复核占锁时的巡检提示，不提交任何云端操作。"""
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


class PoolScanBusyTest(unittest.TestCase):
    def test_busy_scan_is_not_a_failed_or_completed_scan(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        answer = dict(scanned_accounts=0, busy_accounts=1, orphans_found=0, errors=[], items=[])
                        page.route(origin + "/api/pool/scan-orphans", lambda route: route.fulfill(json=answer))
                        page.goto(origin + "/#/gpu-pool")
                        button = page.get_by_role("button", name="扫描游离卡", exact=True)
                        button.click()
                        report = page.get_by_role("status", name="游离卡巡检结果")
                        expect(report).to_contain_text("1 个账号正在抢卡复核，稍后扫描", timeout=2500)
                        expect(report).not_to_contain_text("扫描未完成")
                        expect(report).not_to_contain_text("账号异常")
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= window.innerWidth"))
                        del answer["busy_accounts"]
                        answer["scanned_accounts"] = 1
                        button.click()
                        expect(report).not_to_contain_text("抢卡复核")
                        expect(report).to_contain_text("共检查 1 个账号")
                    finally:
                        context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
