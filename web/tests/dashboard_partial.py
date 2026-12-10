"""运行总览刷新回归：python web/tests/dashboard_partial.py <已内嵌前端的程序>。"""

import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


def test_dashboard_partial_refresh(page, origin):
    with page.expect_response(lambda r: r.url.endswith("/api/accounts") and r.ok):
        page.goto(origin + "/#/dashboard")
    refresh = page.get_by_role("button", name="刷新", exact=True)
    toast = page.get_by_test_id("nexus-toast-stack")
    success = toast.get_by_text("总览驾驶舱数据已刷新", exact=True)
    refresh.click()
    expect(success).to_be_visible()
    score = page.get_by_role("button", name=re.compile(r"安全体检 · \d+ 分"))
    original_score = score.inner_text()
    expect(success).to_have_count(0, timeout=8000)

    paths = ("**/api/accounts", "**/api/system/preflight")
    for path in paths:
        page.route(path, lambda route: route.fulfill(status=503, json={"detail": "演练接口暂时不可用"}))
    with page.expect_response(lambda r: r.url.endswith("/api/accounts") and r.status == 503):
        refresh.click()
    expect(refresh).to_be_enabled(timeout=15000)
    assert success.count() == 0, "账号和体检接口返回 503，其余接口成功，总览仍然提示全部已刷新"
    expect(toast).to_contain_text("部分总览数据刷新失败")
    expect(toast).to_contain_text("账号")
    expect(toast).to_contain_text("安全体检")
    expect(score).to_have_text(original_score)

    for path in paths:
        page.unroute(path)
    with page.expect_response(lambda r: r.url.endswith("/api/system/preflight") and r.ok):
        refresh.click()
    expect(success).to_be_visible()
    assert page.evaluate("document.documentElement.scrollWidth <= innerWidth")


class DashboardRefreshTest(unittest.TestCase):
    def test_partial_refresh_and_retry(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        test_dashboard_partial_refresh(context.new_page(), origin)
                    finally:
                        context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
