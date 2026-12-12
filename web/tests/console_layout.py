"""本地演练验证亮暗主题、导航、窄屏首屏信息和设置分组可访问性。"""
import re
import sys
import unittest

from playwright.sync_api import expect
from browser_simulation import simulation


class ConsoleLayoutTest(unittest.TestCase):
    def test_navigation_and_preferences(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width, theme, scale in ((1440, "light", 100), (768, "dark", 100),
                                        (375, "light", 100), (390, "dark", 125)):
                with self.subTest(width=width, theme=theme, scale=scale):
                    ctx = browser.new_context(viewport={"width": width, "height": 844},
                                              reduced_motion="reduce", color_scheme=theme)
                    try:
                        self.check(ctx, origin, password, width, theme, scale)
                    finally:
                        ctx.close()

    def check(self, ctx, origin, password, width, theme, scale):
        page = ctx.new_page()
        errors = []
        page.on("pageerror", lambda err: errors.append(type(err).__name__))
        page.set_default_timeout(10000)
        page.add_init_script(f"""
            localStorage.setItem('nexus_v2_theme', '{theme}');
            localStorage.setItem('nexus_v2_font_scale', '{scale}');
        """)
        page.goto(origin + "/#/dashboard")
        entry = page.locator('input[autocomplete="current-password"]')
        expect(entry).to_be_visible()
        self.assertEqual(page.locator("html").evaluate("e => e.classList.contains('dark')"), theme == "dark")
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        entry.fill(password)
        page.get_by_role("button", name="进入控制台", exact=True).click()
        expect(page.get_by_role("heading", name="算力总览", exact=True)).to_be_visible()
        expect(page.get_by_text("全池剩余计算单元", exact=True).first).to_be_visible()
        if width >= 1024:
            page.get_by_role("button", name="收起侧边导航").click()
            expand = page.get_by_role("button", name="展开侧边栏").last
            expect(expand).to_be_visible()
            expand.click()
        else:
            opener = page.get_by_role("button", name="打开导航菜单")
            opener.click()
            drawer = page.get_by_role("dialog", name="主导航菜单")
            expect(drawer).to_be_visible()
            page.keyboard.press("Escape")
            expect(drawer).not_to_be_visible()
            expect(opener).to_be_focused()
        for path, title in (("accounts", "账号"), ("gpu-pool", "显卡池"), ("settings", "系统设置")):
            page.goto(origin + "/#/" + path)
            expect(page.get_by_role("heading", level=1, name=title, exact=True)).to_be_visible()
            if path != "settings":
                stats = page.locator(".resource-metrics")
                expect(stats).to_be_visible()
                self.assertEqual(stats.locator(".metric-card").count(), 3)
                if 360 <= width < 640:
                    self.assertLess(stats.bounding_box()["height"], 300)
            self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        tabs = page.get_by_role("tablist", name="系统设置功能分组")
        expect(tabs.get_by_role("tab")).to_have_count(7)
        tabs.get_by_role("tab", name="常规与关于").focus()
        page.keyboard.press("End")
        last = tabs.get_by_role("tab", name="备份与迁移")
        expect(last).to_have_attribute("aria-selected", "true")
        expect(last).to_be_in_viewport(ratio=0.95)
        page.keyboard.press("Home")
        expect(tabs.get_by_role("tab", name="常规与关于")).to_have_attribute("aria-selected", "true")
        expect(page.get_by_placeholder("例如：星穹算力台")).to_be_visible()
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        page.get_by_role("button", name=re.compile("切换(亮|暗)色模式")).click()
        expect(page.get_by_role("button", name="切换亮色模式" if theme == "light" else "切换暗色模式")).to_be_visible()
        self.assertEqual(errors, [])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
