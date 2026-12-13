"""后台恢复时按需加载的路由、工具窗口及未保存输入保护。仅使用本地演练服务。"""
import re
import sys
import unittest
from contextlib import contextmanager
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


@contextmanager
def account_tab(browser, origin, password, width=1440):
    context = login(browser, width, origin, password)
    try:
        page = context.new_page()
        page.set_default_timeout(4500)
        page.goto(origin + "/#/accounts")
        expect(page.get_by_role("button", name="算力换算器")).to_be_visible()
        # 使用另一标签页模拟切出，冻结再恢复旧页，禁止刷新测试页来清掉模块缓存。
        other = context.new_page()
        other.bring_to_front()
        cdp = context.new_cdp_session(page)
        cdp.send("Page.setWebLifecycleState", {"state": "frozen"})
        cdp.send("Page.setWebLifecycleState", {"state": "active"})
        page.bring_to_front()
        other.close()
        yield page
    finally:
        context.close()


def fail_asset(page, name, *, abort=False, persistent=False, until_reload=None):
    misses = []
    def handle(route):
        if until_reload or (misses and not persistent):
            route.continue_()
            return
        misses.append(urlsplit(route.request.url).path)
        if abort:
            route.abort("connectionreset")
        else:
            route.fulfill(status=404, headers={"Cache-Control": "no-store"}, body="gone")
    page.route(re.compile(r"/assets/" + name + r"-[^/?]+\.js(?:\?.*)?$"), handle)
    return misses


def goto_pool(page):
    if page.viewport_size["width"] < 1024:
        page.get_by_role("button", name="打开导航菜单").click()
        page.get_by_role("navigation", name="手机页面导航").get_by_role("link", name="显卡池", exact=True).click()
    else:
        page.locator("aside").get_by_role("link", name="显卡池", exact=True).click()


def replace_build(page, origin):
    """保留旧标签页。新首页换了入口哈希，旧页面分包已下线。"""
    loads = []
    def serve(route):
        res = route.fetch()
        if route.request.is_navigation_request():
            loads.append(True)
            route.fulfill(response=res)
        else:
            updated, changes = re.subn(r"assets/index-[\w-]+\.js", "assets/index-latest.js", res.text())
            assert changes
            route.fulfill(response=res, body=updated)
    page.route(origin + "/", serve)
    return loads


class ResumeTest(unittest.TestCase):
    def test_offline_when_clicked_resumes_on_reconnect(self):
        with simulation(BINARY) as (origin, password, browser, *_), account_tab(browser, origin, password) as page:
            page.wait_for_load_state("networkidle")
            page.context.set_offline(True)
            try:
                page.get_by_role("button", name="算力换算器", exact=True).click()
                page.wait_for_timeout(650)
            finally:
                page.context.set_offline(False)
            expect(page.get_by_role("dialog")).to_contain_text("算力预算与显卡续航换算器", timeout=4500)

    def test_failed_dialog_can_be_opened_again(self):
        with simulation(BINARY) as (origin, password, browser, *_), account_tab(browser, origin, password) as page:
            blocked = [True]
            button = page.get_by_role("button", name="算力换算器", exact=True)
            def respond(route):
                if blocked:
                    route.abort()
                else:
                    route.continue_()
            page.route("**/assets/AccountQuotaCalculatorModal-*.js*", respond)
            button.click()
            expect(page.get_by_role("alert").filter(has_text="页面资源加载失败")).to_be_visible()
            blocked.clear()
            page.get_by_role("button", name="关闭加载提示").click()
            button.click()
            expect(page.get_by_role("dialog")).to_contain_text("算力预算与显卡续航换算器")

    def test_background_update_recovers_target_only_once(self):
        with simulation(BINARY) as (origin, password, browser, *_), account_tab(browser, origin, password) as page:
            # 后台的检查更新按钮可同时处于忙碌状态，它不代表正在提交表单。
            page.get_by_role("button", name="检查更新", exact=True).first.evaluate(
                "button => button.setAttribute('aria-busy', 'true')")
            loads = replace_build(page, origin)
            misses = fail_asset(page, "GpuPoolPage", persistent=True, until_reload=loads)
            goto_pool(page)
            expect(page.get_by_role("heading", name="显卡池", level=1)).to_be_visible(timeout=6500)
            self.assertEqual(len(loads), 1)
            self.assertEqual(urlsplit(page.url).fragment, "/gpu-pool")
            # 第二次故障不能反复重载。
            self.assertTrue(misses)
            fail_asset(page, "RacerPage", persistent=True)
            page.locator("aside").get_by_role("link", name="多区域抢卡", exact=True).click()
            expect(page.get_by_role("alert").filter(has_text="控制台已更新")).to_be_visible()
            self.assertEqual(len(loads), 1)

    def test_reload_does_not_discard_input(self):
        with simulation(BINARY) as (origin, password, browser, *_), account_tab(browser, origin, password) as page:
            page.get_by_role("button", name="手动建档（演练）", exact=True).click()
            field = page.get_by_placeholder("例如：主力 Pro 账号 A1")
            field.fill("草稿不可丢")
            loads = replace_build(page, origin)
            fail_asset(page, "GpuPoolPage", persistent=True)
            # 使用同一页面的 hash 导航模拟浏览器后退/前进，弹窗仍挂载。
            page.evaluate("location.hash = '/gpu-pool'")
            expect(page.get_by_role("alert").filter(has_text="控制台已更新")).to_be_visible()
            expect(field).to_have_value("草稿不可丢")
            self.assertFalse(loads)

    def test_no_document_reload_when_only_css_is_temporarily_missing(self):
        with simulation(BINARY) as (origin, password, browser, *_), account_tab(browser, origin, password) as page:
            loads = []
            failed = []
            def css(route):
                if not failed:
                    failed.append(True)
                    route.abort("connectionreset")
                else:
                    route.continue_()
            page.route(re.compile(r"/assets/GpuPoolPage-[^/?]+\.css(?:\?.*)?$"), css)
            page.on("request", lambda req: loads.append(True) if req.is_navigation_request() else None)
            goto_pool(page)
            expect(page.get_by_role("heading", name="显卡池", level=1)).to_be_visible()
            self.assertTrue(failed)
            self.assertFalse(loads)

    def test_recovered_tab_opens_requested_page(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width), account_tab(browser, origin, password, width) as page:
                    misses = fail_asset(page, "GpuPoolPage")
                    goto_pool(page)
                    expect(page.get_by_role("heading", name="显卡池", level=1)).to_be_visible(timeout=5500)
                    self.assertTrue(misses)
                    self.assertEqual(urlsplit(page.url).fragment, "/gpu-pool")

    def test_failed_button_recovers_without_repeat_click(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for component, button, title in (
                ("AccountQuotaCalculatorModal", "算力换算器", "算力预算与显卡续航换算器"),
                ("AccountFormModal", "手动建档（演练）", "手动新建算力账号")
            ):
                with self.subTest(component=component), account_tab(browser, origin, password) as page:
                    writes = []
                    page.on("request", lambda req: writes.append(req.method) if req.method not in ("GET", "HEAD", "OPTIONS") else None)
                    misses = fail_asset(page, component, abort=True)
                    page.get_by_role("button", name=button, exact=True).click()
                    expect(page.get_by_role("dialog")).to_contain_text(title, timeout=5500)
                    self.assertTrue(misses)
                    self.assertFalse(writes)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
