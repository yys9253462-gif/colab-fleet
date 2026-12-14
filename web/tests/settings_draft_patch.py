"""在隔离面板验证多标签保存、跨分组草稿、重试及代理的显式提交。"""

import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


KEEP = "keep_alive_default_interval_seconds"
BILL = "billing_reconcile_interval_seconds"
BASE = {"site_title": "演练站点", KEEP: 300, BILL: 900, "default_proxy_url": ""}


def title(page):
    return page.get_by_role("textbox", name="控制台站点名称")


def submit(page, button="保存设置"):
    with page.expect_response(lambda r: r.url.endswith("/api/settings") and r.request.method == "PATCH") as response:
        page.get_by_role("button", name=button, exact=True).click()
    return response.value.status


class SettingsDraftPatchTest(unittest.TestCase):
    def test_partial_saves(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            for width in (1440, 390):
                for case in ("独立标签", "规范化等值", "共同草稿与重试", "显式代理"):
                    with self.subTest(width=width, case=case):
                        self.assertTrue(api.patch("/api/settings", data=BASE, headers=headers).ok)
                        context = login(browser, width, origin, password)
                        try:
                            self.check_case(context, origin, case, lambda: api.get("/api/settings", headers=headers).json())
                        finally:
                            context.close()

    def check_case(self, context, origin, case, fetch_saved):
        patches, errors = [], []
        fail_next = False

        def settings(route):
            nonlocal fail_next
            if route.request.method == "PATCH":
                patches.append(route.request.post_data_json)
                if fail_next:
                    fail_next = False
                    route.fulfill(status=503, json={"detail": "演练临时保存失败"})
                    return
            route.continue_()

        context.route(origin + "/api/settings", settings)

        def tab(group="general"):
            page = context.new_page()
            page.on("pageerror", lambda e: errors.append(str(e)))
            page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
            page.goto(origin + "/#/settings?tab=" + group)
            return page

        page = tab()
        expect(title(page)).to_have_value(BASE["site_title"])
        save = page.get_by_role("button", name="保存设置", exact=True)
        if case == "独立标签":
            other = tab("compute")
            keep = other.locator("#settings-keep-alive")
            expect(keep).to_have_value("300")
            keep.fill("450")
            title(page).fill("甲标签保存的标题")
            self.assertEqual(submit(page), 200)
            self.assertEqual(submit(other), 200)
            saved = fetch_saved()
            self.assertEqual(saved["site_title"], "甲标签保存的标题", "第二个标签只改周期，却回退了第一个标签的站点名")
            self.assertEqual(saved[KEEP], 450)
            self.assertEqual(patches, [{"site_title": "甲标签保存的标题"}, {KEEP: 450}])
            other.reload()
            expect(keep).to_have_value("450")
            other.get_by_role("tab", name="常规与关于").click()
            expect(title(other)).to_have_value("甲标签保存的标题")
        elif case == "规范化等值":
            title(page).fill("  演练站点  ")
            page.get_by_role("tab", name="显卡与保活").click()
            page.locator("#settings-keep-alive").fill("300.4")
            page.locator("#settings-reconcile").fill("900.1")
            self.assertTrue(save.is_disabled(), "首尾空格与周期取整后的值均未变，仍然能提交")
            self.assertEqual(patches, [])
        elif case == "共同草稿与重试":
            title(page).fill("  跨分组保存  ")
            page.get_by_role("tab", name="显卡与保活").click()
            page.locator("#settings-keep-alive").fill("1801")
            page.locator("#settings-reconcile").fill("123.6")
            page.get_by_role("tab", name="代理", exact=True).click()
            page.locator("#settings-proxy").fill("   ")
            fail_next = True
            self.assertEqual(submit(page), 503)
            expect(page.get_by_test_id("nexus-toast-stack")).to_contain_text("演练临时保存失败")
            self.assertEqual(fetch_saved()["site_title"], BASE["site_title"])
            page.get_by_role("tab", name="显卡与保活").click()
            expect(page.locator("#settings-keep-alive")).to_have_value("1801")
            self.assertEqual(submit(page), 200)
            expected = {"site_title": "跨分组保存", KEEP: 1800, BILL: 124}
            self.assertEqual(patches, [expected, expected])
            page.reload()
            expect(page.locator("#settings-keep-alive")).to_have_value("1800")
            expect(page.locator("#settings-reconcile")).to_have_value("124")
            page.get_by_role("tab", name="常规与关于").click()
            expect(title(page)).to_have_value("跨分组保存")
        else:
            page.get_by_role("tab", name="代理", exact=True).click()
            local_proxy = "http://127.0.0.1:18273"
            proxy = page.locator("#settings-proxy")
            proxy.fill("  " + local_proxy + "  ")
            self.assertEqual(submit(page), 200)
            expect(proxy).to_have_value("")
            self.assertTrue(fetch_saved()["has_default_proxy"])
            page.get_by_role("tab", name="常规与关于").click()
            title(page).fill("保留代理")
            self.assertEqual(submit(page), 200)
            self.assertTrue(fetch_saved()["has_default_proxy"])
            page.get_by_role("tab", name="代理", exact=True).click()
            clear = page.get_by_role("button", name="清空已存代理", exact=True)
            dialog = page.get_by_role("dialog", name="清空默认出口代理", exact=True)
            clear.click()
            expect(dialog).to_contain_text("依赖默认代理的账号会改用直连")
            dialog.get_by_role("button", name="取消", exact=True).click()
            expect(dialog).to_be_hidden()
            self.assertTrue(fetch_saved()["has_default_proxy"], "取消确认后不应清空代理")
            self.assertEqual(len(patches), 2, "未确认时不应提交清空代理请求")
            clear.click()
            self.assertEqual(submit(page, "确认清空"), 200)
            expect(dialog).to_be_hidden()
            expect(clear).to_have_count(0)
            self.assertFalse(fetch_saved()["has_default_proxy"])
            self.assertEqual(patches, [{"default_proxy_url": local_proxy}, {"site_title": "保留代理"}, {"default_proxy_url": ""}])
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        self.assertFalse([e for e in errors if not e.startswith("Failed to load resource: the server responded with a status of 503")])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
