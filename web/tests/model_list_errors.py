"""使用已内嵌前端的二进制验证模型列表：python web/tests/model_list_errors.py <二进制路径>。"""

import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


def test_model_list_error_and_retry(context, origin, path, endpoint, empty_title):
    page = context.new_page()
    unavailable = True
    target = re.compile(re.escape(origin + endpoint) + r"(?:\?.*)?$")

    def handle_list(route):
        if unavailable:
            route.fulfill(status=503, json={"detail": "本地演练列表暂时不可用"})
        else:
            route.continue_()

    try:
        page.route(target, handle_list)
        with page.expect_response(lambda r: target.fullmatch(r.url) and r.status == 503):
            page.goto(f"{origin}/#/{path}")
        alert = page.get_by_role("alert").filter(has_text="本地演练列表暂时不可用")
        empty = page.get_by_text(empty_title, exact=True)
        expect(alert.or_(empty).first).to_be_visible(timeout=10000)
        assert not empty.is_visible(), f"列表接口返回 503，页面误报「{empty_title}」"
        expect(alert).to_be_visible()

        def retry():
            with page.expect_response(lambda r: target.fullmatch(r.url) and r.ok):
                alert.get_by_role("button", name="立即重试", exact=True).click()
            expect(alert).to_have_count(0)

        unavailable = False
        retry()
        if path == "recipes":
            item = page.locator("h3[title]").first
            expect(item).to_be_visible()
            previous = page.get_by_title(item.get_attribute("title"), exact=True).first
            refresh = page.get_by_title("刷新模型列表", exact=True)
        else:
            previous = empty
            refresh = page.get_by_role("button", name="刷新", exact=True)
        expect(previous).to_be_visible()

        # 再次读取失败时，原来已加载的配方或确认过的空列表依然可见。
        unavailable = True
        with page.expect_response(lambda r: target.fullmatch(r.url) and r.status == 503):
            refresh.click()
        expect(alert).to_be_visible(timeout=10000)
        expect(previous).to_be_visible()
        unavailable = False
        retry()
        expect(previous).to_be_visible()
    finally:
        page.close()


class ModelListBrowserTest(unittest.TestCase):
    def test_list_errors(self):
        pages = [
            ("recipes", "/api/recipes", "未找到匹配的开源模型配方"),
            ("deployments", "/api/recipes/deployments", "当前没有运行中的在线模型"),
        ]
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                for path, endpoint, empty_title in pages:
                    with self.subTest(width=width, page=path):
                        test_model_list_error_and_retry(context, origin, path, endpoint, empty_title)
                context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
