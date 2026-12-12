"""验证同一浏览器中已经打开的面板跟随登录、退出和再次登录。"""
import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


def sign_in(page, password):
    page.locator('input[autocomplete="current-password"]').fill(password)
    with page.expect_response(lambda r: r.url.endswith("/api/auth/login") and r.ok):
        page.get_by_role("button", name="进入控制台", exact=True).click()
    expect(page.locator('input[autocomplete="current-password"]')).to_have_count(0)


def sign_out(page, width):
    if width == 390:
        page.get_by_role("button", name=re.compile("更多|打开导航")).last.click()
    with page.expect_response(lambda r: r.url.endswith("/api/auth/logout") and r.ok):
        page.get_by_role("button", name="退出登录", exact=True).click()
    expect(page.locator('input[autocomplete="current-password"]')).to_be_visible()


class SessionTabSyncTest(unittest.TestCase):
    def test_logout_while_other_tab_waits_for_reconnect(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, pwd, browser, *_):
                ctx = login(browser, width, origin, pwd)
                try:
                    first, second = ctx.new_page(), ctx.new_page()
                    first.goto(origin + "/#/accounts")
                    expect(first.get_by_role("heading", name="接入算力账号")).to_be_visible()
                    second.route("**/api/auth/status",
                                 lambda route: route.fulfill(status=503, json={"detail": "演练暂时离线"}),
                                 times=1)
                    second.goto(origin + "/#/settings?tab=security")
                    retry = second.get_by_role("button", name="重新连接", exact=True)
                    expect(retry).to_be_visible()
                    sign_out(first, width)
                    expect(retry).not_to_be_visible()
                    expect(second.locator('input[autocomplete="current-password"]')).to_be_visible()
                    sign_in(first, pwd)
                    expect(second.get_by_role("tab", name="口令与会话")).to_have_attribute("aria-selected", "true")
                finally:
                    ctx.close()

    def test_logout_while_other_tab_is_verifying(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, pwd, browser, *_):
                ctx = browser.new_context(viewport={"width": width, "height": 900})
                try:
                    first, second = ctx.new_page(), ctx.new_page()
                    for page in (first, second):
                        page.goto(origin + "/#/accounts")
                        expect(page.locator('input[autocomplete="current-password"]')).to_be_visible()
                    status = origin + "/api/auth/status"
                    held = []
                    first.route(status, lambda route: held.append(route), times=1)
                    with first.expect_request(status):
                        sign_in(second, pwd)
                    response = held[0].fetch()
                    self.assertTrue(response.json()["authenticated"])
                    sign_out(second, width)
                    box = first.locator('input[autocomplete="current-password"]')
                    try:
                        expect(box).to_be_visible(timeout=2000)
                    finally:
                        held[0].fulfill(response=response)
                    expect(box).to_be_visible()
                    sign_in(second, pwd)
                    expect(first.get_by_role("heading", name="接入算力账号")).to_be_visible()
                finally:
                    ctx.close()

    def test_late_logout_does_not_redirect_the_replacement(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, pwd, browser, *_):
                ctx = login(browser, width, origin, pwd)
                try:
                    first, second = ctx.new_page(), ctx.new_page()
                    for page in (first, second):
                        page.goto(origin + "/#/accounts")
                        expect(page.get_by_role("heading", name="接入算力账号")).to_be_visible()
                    held = []
                    endpoint = origin + "/api/auth/logout"
                    first.route(endpoint, lambda r: held.append(r), times=1)
                    if width == 390:
                        first.get_by_role("button", name=re.compile("更多|打开导航")).last.click()
                    with first.expect_request(endpoint):
                        first.get_by_role("button", name="退出登录", exact=True).click()
                    old = held[0].fetch()
                    self.assertTrue(old.ok)
                    sign_out(second, width)
                    sign_in(second, pwd)
                    expect(first.get_by_role("heading", name="接入算力账号")).to_be_visible()
                    with first.expect_response(endpoint):
                        held[0].fulfill(response=old)
                    first.evaluate("() => new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done)))")
                    expect(first.get_by_test_id("nexus-toast-stack")).not_to_contain_text("已安全退出登录", timeout=800)
                    expect(first).to_have_url(origin + "/#/accounts", timeout=1200)
                finally:
                    ctx.close()

    def test_open_page_follows_other_tab(self):
        for width in (1440, 390):
            for case in ("退出隐藏旧内容", "登录回到原页面", "重新核验失败可重试", "保留无关标签选择"):
                with self.subTest(width=width, case=case), simulation(BINARY) as (origin, pwd, browser, *_):
                    signed_in = case in ("退出隐藏旧内容", "保留无关标签选择")
                    ctx = login(browser, width, origin, pwd) if signed_in else browser.new_context(
                        viewport={"width": width, "height": 900})
                    try:
                        first, second = ctx.new_page(), ctx.new_page()
                        errors = []
                        first.on("pageerror", lambda err: errors.append(type(err).__name__))
                        first.goto(origin + "/#/settings?tab=security")
                        second.goto(origin + "/#/accounts")
                        tab = first.get_by_role("tab", name="口令与会话")
                        login_box = first.locator('input[autocomplete="current-password"]')
                        if signed_in:
                            expect(tab).to_have_attribute("aria-selected", "true")
                            expect(second.get_by_role("heading", name="接入算力账号")).to_be_visible()
                            if case == "保留无关标签选择":
                                second.get_by_title(re.compile(".*隐私.*")).filter(visible=True).first.click()
                                expect(tab).to_have_attribute("aria-selected", "true")
                            else:
                                sign_out(second, width)
                                expect(tab).to_have_count(0, timeout=2500)
                                expect(login_box).to_be_visible()
                                sign_in(second, pwd)
                                expect(tab).to_have_attribute("aria-selected", "true")
                        else:
                            expect(login_box).to_be_visible()
                            if case == "重新核验失败可重试":
                                first.route("**/api/auth/status", lambda r: r.fulfill(
                                    status=503, json={"detail":"演练服务暂时不可用"}), times=1)
                            sign_in(second, pwd)
                            if case == "重新核验失败可重试":
                                retry = first.get_by_role("button", name="重新连接", exact=True)
                                expect(retry).to_be_visible(timeout=2500)
                                expect(tab).to_have_count(0)
                                retry.click()
                            expect(tab).to_have_attribute("aria-selected", "true", timeout=2500)
                        expect(first).to_have_url(origin + "/#/settings?tab=security")
                        self.assertEqual(errors, [])
                        self.assertTrue(first.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                    finally:
                        ctx.close()

    def test_signing_in_again_reads_current_account_card(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, pwd, browser, api, headers, _):
                account = api.post("/api/accounts", headers=headers, data={
                    "alias": "旧页面演练账号", "email": "tabs@example.invalid", "role": "compute"})
                self.assertTrue(account.ok)
                ctx = login(browser, width, origin, pwd)
                try:
                    page = ctx.new_page()
                    page.goto(origin + "/#/accounts")
                    old = page.get_by_text("旧页面演练账号", exact=True)
                    expect(old).to_be_visible()
                    sign_out(page, width)
                    changed = api.patch("/api/accounts/" + account.json()["id"], headers=headers,
                                        data={"alias": "下一会话演练账号"})
                    self.assertTrue(changed.ok)
                    held = []
                    page.route(origin + "/api/accounts", lambda route: held.append(route))
                    sign_in(page, pwd)
                    page.goto(origin + "/#/accounts")
                    expect(page.get_by_role("heading", name="接入算力账号")).to_be_visible()
                    self.assertFalse(old.is_visible(), "下一次登录时短暂使用了上次登录的账号数据")
                    self.assertTrue(held, "新会话应自行获取账号清单")
                    for pending in held:
                        pending.continue_()
                    expect(page.get_by_text("下一会话演练账号", exact=True)).to_be_visible()
                finally:
                    ctx.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
