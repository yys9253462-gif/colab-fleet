"""演练控制台版本入口，所有更新请求都由本机合成回执接管。"""
import re
import sys
import unittest

from playwright.sync_api import expect
from browser_simulation import login, simulation


def status(tag="v2.2.2", comparison="current", **extra):
    result = dict(current_version="2.2.2+abcdef0", comparison=comparison, checking=False, check_error="",
                  releases=[], releases_url="https://example.invalid/releases", checked_at="",
                  install_supported=True, install_state="idle", install_tag="", install_hint="", install_message="")
    if tag:
        result.update(latest=dict(tag=tag, title="演练版本", url="", notes="演练更新说明",
                                  published_at="2026-12-10T00:00:00Z"), checked_at="2026-12-11T02:00:00Z")
    return {**result, **extra}


class SidebarVersionCheck(unittest.TestCase):
    def test_sidebar_version_check(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                for case in ("检查与设置同步", "离线与重试", "启动时尚无版本", "安装中"):
                    with self.subTest(width=width, case=case):
                        context = login(browser, width, origin, password)
                        try:
                            self.check(context.new_page(), origin, width, case)
                        finally:
                            context.close()

    def test_zoom_and_late_status(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            ctx = login(browser, 1280, origin, password)
            try:
                page = ctx.new_page()
                page.clock.install()
                page.add_init_script("localStorage.setItem('nexus_v2_font_scale','125')")
                pending, writes = [], []
                endpoint = origin + "/api/system/updates"

                def answer(route):
                    req = route.request
                    if req.url == endpoint and req.method == "GET":
                        pending.append(route)
                    elif req.url == endpoint + "/check" and req.method == "POST":
                        writes.append(req)
                        if len(writes) == 1:
                            route.fulfill(json=status("v2.3.10", "available"))
                        else:
                            route.fulfill(status=503, json={"detail": "演练连接中断"})
                    else:
                        route.abort()

                page.route(endpoint + "**", answer)
                with page.expect_request(endpoint):
                    page.goto(origin + "/#/dashboard")
                sidebar = page.locator("aside.nexus-sidebar:visible")
                check = sidebar.get_by_role("button", name="检查更新", exact=True)
                check.evaluate("el => { el.click(); el.click() }")
                expect(sidebar).to_contain_text("v2.3.10")
                self.assertEqual(len(writes), 1)
                pending.pop(0).fulfill(json=status())
                page.evaluate("() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))")
                for label in ("最新", "上次"):
                    with self.subTest(label=label):
                        expect(sidebar).to_contain_text(label)
                        version = sidebar.get_by_text("v2.3.10", exact=True)
                        expect(version).to_be_visible()
                        self.assertTrue(version.evaluate("e => e.scrollWidth <= e.clientWidth + 1"),
                                        "放大字号后应完整显示版本号")
                    if label == "最新":
                        check.click()
                        expect(page.get_by_test_id("nexus-toast-stack")).to_contain_text("检查更新失败")
                self.assertEqual(len(writes), 2)
            finally:
                ctx.close()

    def check(self, page, origin, width, case):
        page.set_default_timeout(5000)
        page.clock.install()
        endpoint = origin + "/api/system/updates"
        current = status()
        held, posts, reads, unexpected, errors = [], [], [], [], []
        if case == "启动时尚无版本":
            current = status("", "unknown")
        if case == "安装中":
            current = status("v2.3.0", "available", install_state="running", install_tag="v2.3.0")

        def route(request):
            req = request.request
            if req.url == endpoint and req.method == "GET":
                reads.append(True)
                request.fulfill(json=current)
            elif req.url == endpoint + "/check" and req.method == "POST":
                posts.append(True)
                held.append(request)
            else:
                unexpected.append(req.method)
                request.abort()

        page.route(endpoint + "**", route)
        page.on("pageerror", lambda error: errors.append(type(error).__name__))
        page.goto(origin + "/#/gpu-pool")
        if width < 1024:
            page.get_by_role("button", name="打开导航菜单").click()
        sidebar = page.locator("aside.nexus-sidebar:visible")
        check = sidebar.get_by_role("button", name="检查更新", exact=True)
        expect(sidebar).to_be_visible()
        expect(check).to_be_visible(timeout=1200)
        expect(sidebar).to_contain_text("v2.2.2")
        self.assertFalse(posts)
        if case == "启动时尚无版本":
            expect(sidebar).to_contain_text("待获取")
            current = status("v2.3.0", "unknown")
            page.clock.fast_forward(6000)
            expect(sidebar).to_contain_text("v2.3.0", timeout=2000)
            self.assertGreaterEqual(len(reads), 2)
            self.assertFalse(posts, "自动刷新只能读取面板已有的版本状态")
        elif case == "安装中":
            expect(check).to_be_disabled()
            self.assertFalse(posts)
        else:
            expect(sidebar.get_by_role("link", name=re.compile("最新.*v2.2.2"))).to_be_visible()
            with page.expect_request(endpoint + "/check"):
                check.click()
            expect(check).to_be_disabled()
            check.evaluate("el => el.click()")
            self.assertEqual(len(posts), 1)
            if case == "检查与设置同步":
                sidebar.get_by_role("link", name=re.compile("最新.*v2.2.2")).click()
                panel = page.locator("#software-updates")
                expect(panel).to_be_in_viewport()
                panel_check = panel.get_by_role("button", name=re.compile("检查"))
                expect(panel_check).to_be_disabled()
                current = status("v2.3.0", "available")
                held.pop().fulfill(json=current)
                expect(panel.get_by_text("v2.3.0", exact=True).first).to_be_visible()
                expect(panel_check).to_be_enabled()
                if width < 1024:
                    page.get_by_role("button", name="打开导航菜单").click()
                expect(sidebar).to_contain_text("v2.3.0")
                if width >= 1024:
                    sidebar.get_by_role("button", name="收起侧边导航").click()
                    expect(check).to_be_visible()
                    with page.expect_request(endpoint + "/check"):
                        check.click()
                    expect(panel_check).to_be_disabled()
                    held.pop().fulfill(json=current)
                    expect(check).to_be_enabled()
            else:
                held.pop().fulfill(json=status("v2.2.3", "available", check_error="演练检查失败"))
                expect(sidebar).to_contain_text("上次")
                expect(sidebar).to_contain_text("v2.2.3")
                expect(page.get_by_role("link", name=re.compile("有新版本"))).to_have_count(0)
                with page.expect_request(endpoint + "/check"):
                    check.click()
                held.pop().fulfill(json=status("v2.2.4", "available"))
                expect(sidebar.get_by_role("link", name=re.compile("最新.*v2.2.4"))).to_be_visible()
                expect(check).to_be_enabled()
        self.assertFalse(unexpected, "检查版本不应触发安装")
        self.assertFalse(errors)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth+1"))
        self.assertTrue(sidebar.evaluate("e => e.scrollWidth <= e.clientWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
