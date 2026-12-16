"""仅在演练服务中模拟来自账号接口的官方资格，不向云端申请。"""
import sys
import unittest
from pathlib import Path

from playwright.sync_api import expect
from browser_simulation import login, simulation
from racer_experience import add_account


class RacerEntitlementsTest(unittest.TestCase):
    def test_permissions_by_account(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            a = add_account(api, headers, "limited")
            b = add_account(api, headers, "permitted")
            view = api.get("/api/accounts", headers=headers).json()
            view["mode"] = "live"
            for acc in view["items"]:
                acc.update(
                    cli_managed=True,
                    cli_web_oauth=False,
                    entitlements=dict(
                        hardware_fresh=True,
                        hardware_status="ok",
                        eligible_gpus=["T4", "A100"] + (["H100"] if acc["id"] == b else []),
                        ineligible_gpus=["H100"] if acc["id"] == a else [],
                    ),
                )
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.route("**/api/accounts", lambda route: route.fulfill(json=view))
                        page.goto(origin + "/#/racer?account=" + a + "&gpu=H100-80GB")
                        start = page.get_by_role("button", name="启动并发抢卡", exact=True)
                        expect(page.get_by_test_id("gpu-permission-note")).to_contain_text("均无")
                        expect(start).to_be_disabled()
                        page.get_by_role("button", name="恢复全池", exact=True).click()
                        expect(page.get_by_test_id("gpu-permission-note")).to_contain_text("跳过")
                        expect(page.get_by_test_id("gpu-permission-note")).to_contain_text("H100")
                        expect(start).to_be_enabled()
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                        page.goto(origin + "/#/racer?single=1&account=" + a + "&gpu=H100-80GB")
                        selector = page.get_by_label("显卡型号", exact=True)
                        expect(selector.locator('option[value="H100-80GB"]')).to_have_js_property("disabled", True)
                        submit = page.get_by_role("button", name="提交单次申请")
                        expect(submit).to_be_disabled()
                        selector.select_option("A100-80GB")
                        expect(submit).to_be_enabled()
                    finally:
                        context.close()

    def test_default_pool_can_use_an_account_after_cooldown(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            add_account(api, headers, "restored")
            view = api.get("/api/accounts", headers=headers).json()
            view["mode"] = "live"
            view["items"][0].update(cli_managed=True, cli_web_oauth=False, cooldown_until="2020-01-01T00:00:00Z",
                                    entitlements=dict(hardware_fresh=True, hardware_status="ok", eligible_gpus=["H100"]))
            context = login(browser, 1440, origin, password)
            try:
                page = context.new_page()
                page.route("**/api/accounts", lambda route: route.fulfill(json=view))
                page.goto(origin + "/#/racer?gpu=H100-80GB")
                expect(page.get_by_role("button", name="启动并发抢卡", exact=True)).to_be_enabled()
            finally:
                context.close()

    def test_unknown_eligibility_keeps_the_original_request(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            a = add_account(api, headers, "stale")
            view = api.get("/api/accounts", headers=headers).json()
            view["mode"] = "live"
            view["items"][0].update(cli_managed=True, cli_web_oauth=False, entitlements=dict(
                hardware_fresh=False, hardware_status="unavailable", ineligible_gpus=["H100"]))
            context = login(browser, 390, origin, password)
            try:
                page = context.new_page()
                page.route("**/api/accounts", lambda route: route.fulfill(json=view))
                page.goto(origin + "/#/racer?account=" + a + "&gpu=H100-80GB")
                expect(page.get_by_role("button", name="启动并发抢卡", exact=True)).to_be_enabled()
                expect(page.get_by_test_id("gpu-permission-note")).to_contain_text("待核对")
            finally:
                context.close()


if __name__ == "__main__":
    BINARY = Path(sys.argv.pop(1)).resolve()
    unittest.main()
