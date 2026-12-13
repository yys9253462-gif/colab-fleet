"""控制台全页布局与共享提示条回归，仅访问隔离的本地演练面板。"""
import sys
import unittest
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


PAGES = ("dashboard", "accounts", "gpu-pool", "racer", "proxies", "recipes",
         "deployments", "playground", "training", "workbench", "ledger", "settings")


class ResponsiveConsoleTest(unittest.TestCase):
    def test_tip_does_not_cover_details(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (320, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        page = ctx.new_page()
                        page.add_init_script("localStorage.setItem('nexus_v2_font_scale','135')")
                        page.goto(origin + "/#/ledger")
                        tip = page.locator('main aside[aria-label^="操作提示"]').first
                        title = tip.locator("button[aria-expanded]")
                        toggle = tip.get_by_role("button", name="展开详细说明")
                        expect(toggle).to_be_visible()
                        self.assertTrue(title.evaluate("e=>e.scrollWidth<=e.clientWidth+1"),
                                        "提示标题溢出按钮，可能盖住右侧的详情入口")
                        toggle.click()
                        expect(title).to_have_attribute("aria-expanded", "true")
                        tip.get_by_role("button", name="收起详细说明").click()
                        expect(title).to_have_attribute("aria-expanded", "false")
                    finally:
                        ctx.close()

    def test_page_search_and_keyboard(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        page = ctx.new_page()
                        page.set_default_timeout(5000)
                        page.goto(origin + "/#/dashboard")
                        page.get_by_role("button", name="快捷跳转", exact=True).click()
                        dialog = page.get_by_test_id("command-palette-modal")
                        field = dialog.get_by_role("textbox", name="搜索功能、模型和节点")
                        expect(field).to_be_focused()
                        field.fill("不可能匹配的功能名" * 12)
                        expect(dialog).to_contain_text("未找到匹配")
                        self.assertTrue(dialog.evaluate("e=>e.scrollWidth<=e.clientWidth+1"))
                        dialog.get_by_role("button", name="清空搜索词").click()
                        expect(field).to_have_value("")
                        field.fill("显卡池")
                        expect(dialog.get_by_text("显卡池", exact=True)).to_be_visible()
                        field.press("Escape")
                        expect(dialog).not_to_be_visible()
                        if width >= 1024:
                            page.get_by_role("button", name="收起侧边导航", exact=True).click()
                            expect(page.locator(".menu-rail")).to_be_visible()
                            page.locator(".menu-rail").get_by_role("link", name="显卡池", exact=True).click()
                        else:
                            page.get_by_role("button", name="打开导航菜单").click()
                            page.get_by_role("navigation", name="手机页面导航").get_by_role(
                                "link", name="显卡池", exact=True).click()
                        expect(page.get_by_role("heading", name="显卡池", level=1, exact=True)).to_be_visible()
                    finally:
                        ctx.close()

    def test_small_screen_actions_fit(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            ctx = login(browser, 320, origin, password)
            try:
                page = ctx.new_page()
                page.add_init_script("localStorage.setItem('nexus_v2_font_scale', '135')")
                page.goto(origin + "/#/accounts")
                actions = page.get_by_role("group", name="账号操作")
                expect(actions.get_by_role("button", name="手动建档（演练）")).to_be_visible()
                page.evaluate("document.fonts.ready")
                self.assertTrue(actions.locator("button").evaluate_all(
                    "buttons => buttons.every(e=>e.scrollWidth<=e.clientWidth+1)"
                ), "账号操作按钮文字超出边界")
            finally:
                ctx.close()

    def test_large_text_header(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            ctx = login(browser, 1280, origin, password)
            try:
                page = ctx.new_page()
                page.add_init_script("localStorage.setItem('nexus_v2_font_scale','125')")
                page.goto(origin + "/#/playground")
                label = page.locator(".quick-find").get_by_text("搜索功能", exact=True)
                expect(label).to_be_visible()
                page.evaluate("document.fonts.ready")
                self.assertTrue(label.evaluate(
                    "el => el.offsetHeight <= parseFloat(getComputedStyle(el).lineHeight)+1"
                ), "顶部搜索框在 125% 字号下应保持单行")
                mode = page.locator(".rail-footer").get_by_text("仿真演练", exact=True)
                self.assertTrue(mode.evaluate("e=>e.scrollWidth<=e.clientWidth+1"), "侧栏模式应完整显示")
            finally:
                ctx.close()

    def test_all_pages_fit(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width, scale in ((1440, 100), (375, 125), (320, 135)):
                ctx = login(browser, width, origin, password)
                try:
                    page = ctx.new_page()
                    errors = []
                    page.on("pageerror", lambda e: errors.append(type(e).__name__))
                    page.route("**/*", lambda r: r.continue_() if r.request.url.startswith(origin + "/") else r.abort())
                    page.add_init_script(f"localStorage.setItem('nexus_v2_font_scale','{scale}')")
                    for path in PAGES:
                        with self.subTest(width=width, path=path):
                            page.goto(origin + "/#/" + path)
                            page.wait_for_function("route => location.hash.split('?')[0] === '#/'+route", arg=path)
                            expect(page.locator("#main-content > :not(.fixed)").last).to_be_visible()
                            page.wait_for_timeout(300)
                            self.assertEqual(urlsplit(page.url).fragment.split('?')[0], "/" + path)
                            self.assertTrue(page.evaluate(
                                "document.documentElement.scrollWidth <= innerWidth+1"
                            ), "页面横向溢出")
                            self.assertEqual(errors, [])
                finally:
                    ctx.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
