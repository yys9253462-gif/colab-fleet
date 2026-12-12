"""使用 example.invalid 合成邮箱核对隐私设置的初始读取和设备手动选择。"""
import re
import sys
import unittest
from pathlib import Path

from playwright.sync_api import expect
from browser_simulation import login, simulation

EMAIL = "guideprivacy01@example.invalid"


class PrivacyPreferenceTest(unittest.TestCase):
    def test_account_card_masks_alias_and_hover_text(self):
        label = "星河演练别名仅供屏幕测试"
        with simulation(BINARY) as (origin, pwd, browser, api, headers, _):
            self.assertTrue(api.post("/api/accounts", headers=headers, data={
                "alias": label, "email": EMAIL, "role": "compute", "cu_balance": 100}).ok)
            self.assertTrue(api.post("/api/accounts", headers=headers, data={
                "alias": "龘", "email": "short-name@example.invalid", "role": "compute", "cu_balance": 100}).ok)
            self.assertTrue(api.patch("/api/settings", headers=headers, data={"privacy_mask_default": False}).ok)
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, pwd)
                    try:
                        page = ctx.new_page()
                        page.goto(origin + "/#/accounts")
                        main = page.get_by_role("main")
                        expect(main.get_by_text(label, exact=True)).to_be_visible()
                        toggle = page.get_by_title(re.compile(".*隐私.*")).filter(visible=True).first
                        toggle.click()
                        expect(main.get_by_text(EMAIL, exact=True)).to_have_count(0)
                        expect(main.get_by_text(label, exact=True)).to_have_count(0, timeout=2500)
                        self.assertNotIn("龘", main.inner_text())
                        self.assertTrue(all(label not in text and "龘" not in text for text in main.locator("[title]").evaluate_all(
                            "elements => elements.map(element => element.title)")))
                        toggle.click()
                        expect(main.get_by_text(label, exact=True)).to_be_visible()
                        expect(main.get_by_text("龘", exact=True)).to_be_visible()
                    finally:
                        ctx.close()

    def test_return_to_site_default_without_saving_settings(self):
        with simulation(BINARY) as (origin, pwd, browser, api, headers, _):
            self.assertTrue(api.post("/api/accounts", headers=headers, data={
                "alias": "恢复默认演练", "email": EMAIL, "role": "compute"}).ok)
            self.assertTrue(api.patch("/api/settings", headers=headers, data={"privacy_mask_default": False}).ok)
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, pwd)
                    try:
                        a, settings = ctx.new_page(), ctx.new_page()
                        a.goto(origin + "/#/accounts")
                        address = a.get_by_role("main").get_by_text(EMAIL, exact=True)
                        expect(address).to_be_visible()
                        a.get_by_title(re.compile(".*隐私.*")).filter(visible=True).first.click()
                        expect(address).to_have_count(0)
                        writes = []
                        settings.on("request", lambda req:writes.append(req.method)
                                    if req.url == origin + "/api/settings" and req.method != "GET" else None)
                        settings.goto(origin + "/#/settings?tab=general")
                        reset = settings.get_by_role("button", name="跟随站点默认", exact=True)
                        expect(reset).to_be_visible(timeout=2500)
                        reset.click()
                        expect(address).to_be_visible()
                        self.assertIsNone(settings.evaluate("localStorage.getItem('nexus_v2_privacy')"))
                        self.assertEqual(writes, [])
                        a.reload()
                        expect(address).to_be_visible()
                    finally:
                        ctx.close()

    def test_denied_preference_storage_keeps_the_tab_choice(self):
        with simulation(BINARY) as (origin, pwd, browser, api, headers, _):
            self.assertTrue(api.post("/api/accounts", headers=headers, data={
                "alias": "受限存储演练", "email": EMAIL, "role": "compute"}).ok)
            self.assertTrue(api.patch("/api/settings", headers=headers, data={"privacy_mask_default": False}).ok)
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, pwd)
                    try:
                        ctx.add_init_script("""
                            for (const name of ['getItem','setItem']) {
                                const original = Storage.prototype[name];
                                Storage.prototype[name] = function(key, ...args) {
                                    if (key === 'nexus_v2_privacy') throw new DOMException('演练受限', 'SecurityError');
                                    return original.call(this, key, ...args);
                                };
                            }""")
                        page = ctx.new_page()
                        page.goto(origin + "/#/accounts")
                        main = page.get_by_role("main")
                        expect(main.get_by_text(EMAIL, exact=True)).to_be_visible()
                        page.get_by_title(re.compile(".*隐私.*")).filter(visible=True).first.click()
                        expect(main.get_by_text(EMAIL, exact=True)).to_have_count(0)
                        page.goto(origin + "/#/settings?tab=general")
                        field = main.get_by_role("textbox", name="控制台站点名称")
                        field.fill(f"仅标题变动 {width}")
                        with page.expect_response(lambda r:r.url == origin + "/api/settings" and r.request.method == "PATCH" and r.ok):
                            main.get_by_role("button", name="保存设置", exact=True).click()
                        page.goto(origin + "/#/accounts")
                        expect(main.get_by_text(re.compile("@example.invalid"))).to_be_visible()
                        expect(main.get_by_text(EMAIL, exact=True)).to_have_count(0, timeout=2500)
                    finally:
                        ctx.close()

    def test_manual_mask_follows_the_same_browser(self):
        with simulation(BINARY) as (origin, pwd, browser, api, headers, _):
            account = api.post("/api/accounts", headers=headers, data={
                "alias": "双页隐私演练", "email": EMAIL, "tier": "free", "role": "compute"})
            self.assertTrue(account.ok)
            self.assertTrue(api.patch("/api/settings", headers=headers, data={"privacy_mask_default": False}).ok)
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, pwd)
                    try:
                        first, second = ctx.new_page(), ctx.new_page()
                        for page in (first, second):
                            page.goto(origin + "/#/accounts")
                            expect(page.get_by_role("main").get_by_text(EMAIL, exact=True)).to_be_visible()
                        first.get_by_title(re.compile(".*隐私.*")).filter(visible=True).first.click()
                        expect(first.get_by_role("main").get_by_text(EMAIL, exact=True)).to_have_count(0)
                        expect(second.get_by_role("main").get_by_text(EMAIL, exact=True)).to_have_count(0, timeout=2500)
                        second.get_by_title(re.compile(".*隐私.*")).filter(visible=True).first.click()
                        expect(first.get_by_role("main").get_by_text(EMAIL, exact=True)).to_be_visible()
                    finally:
                        ctx.close()

    def test_delayed_setting_and_explicit_preference(self):
        for width in (1440, 390):
            for case in ("等待首次设置", "遵循当前默认值", "保留手动选择", "保留手动关闭"):
                with self.subTest(width=width, case=case), simulation(BINARY) as (origin, pwd, browser, api, headers, data):
                    account = api.post("/api/accounts", headers=headers, data={
                        "alias": "隐私设置演练", "email": EMAIL, "tier": "free", "role": "compute"})
                    self.assertTrue(account.ok, account.status)
                    default = case != "保留手动选择"
                    self.assertTrue(api.patch("/api/settings", headers=headers, data={"privacy_mask_default": default}).ok)
                    ctx = login(browser, width, origin, pwd)
                    try:
                        page = ctx.new_page()
                        if case == "等待首次设置":
                            # 登录使用单独页面，此处模拟本设备尚未保存任何手动偏好。
                            page.goto(origin + "/#/accounts")
                            page.evaluate("localStorage.removeItem('nexus_v2_privacy')")
                            pending = []
                            page.route(origin + "/api/settings", lambda route: pending.append(route))
                            with page.expect_request(lambda r:r.url == origin + "/api/settings"):
                                page.reload()
                            main = page.get_by_role("main")
                            expect(main.get_by_text(re.compile("@example.invalid"))).to_be_visible()
                            self.assertFalse(main.get_by_text(EMAIL, exact=True).is_visible(),
                                             "设备尚未读到隐私默认值时短暂显示了完整合成邮箱")
                            with page.expect_response(lambda r:r.url == origin + "/api/settings"):
                                pending[0].continue_()
                            expect(main.get_by_text(EMAIL, exact=True)).to_have_count(0)
                        else:
                            page.goto(origin + "/#/accounts")
                            main = page.get_by_role("main")
                            expect(main.get_by_text(re.compile("@example.invalid"))).to_be_visible()
                            if case == "保留手动选择":
                                expect(main.get_by_text(EMAIL, exact=True)).to_be_visible()
                                page.get_by_title(re.compile(".*隐私.*")).filter(visible=True).first.click()
                                expect(main.get_by_text(EMAIL, exact=True)).to_have_count(0)
                            elif case == "保留手动关闭":
                                expect(main.get_by_text(EMAIL, exact=True)).to_have_count(0)
                                page.get_by_title(re.compile(".*隐私.*")).filter(visible=True).first.click()
                                expect(main.get_by_text(EMAIL, exact=True)).to_be_visible()
                            else:
                                expect(main.get_by_text(EMAIL, exact=True)).to_have_count(0)
                            self.assertTrue(api.patch("/api/settings", headers=headers,
                                                      data={"privacy_mask_default": case == "保留手动关闭"}).ok)
                            page.reload()
                            expect(main.get_by_text(re.compile("@example.invalid"))).to_be_visible()
                            if case in ("遵循当前默认值", "保留手动关闭"):
                                expect(main.get_by_text(EMAIL, exact=True)).to_be_visible(timeout=2500)
                            else:
                                expect(main.get_by_text(EMAIL, exact=True)).to_have_count(0)
                    finally:
                        ctx.close()
                self.assertFalse(Path(data).exists())


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
