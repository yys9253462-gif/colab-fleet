"""仅在演练服务中模拟来自账号接口的官方资格，不向云端申请。"""
import sys
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path

from playwright.sync_api import expect
from browser_simulation import login, simulation
from racer_experience import add_account


class RacerEntitlementsTest(unittest.TestCase):
    def test_zero_cu_and_history_share_a_recheck_including_failure(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            target = add_account(api, headers, "private-zero")
            view = api.get("/api/accounts", headers=headers).json()
            view["mode"] = "live"
            item = view["items"][0]
            checked = datetime.now(timezone.utc).isoformat()
            item.update(cli_managed=True, cli_web_oauth=False, cu_balance=0, cu_balance_reported=True,
                        entitlements=dict(hardware_fresh=True, hardware_status="ok",
                                          hardware_checked_at=checked, ineligible_gpus=["T4"]))
            task = dict(id="blocked-t4", mode="live", name="测试历史", status="failed", account_ids=[target],
                        gpu_priority=["T4-16GB"], zero_cu_t4=True, created_at=checked, logs=[])
            context = login(browser, 390, origin, password)
            try:
                page = context.new_page()
                page.add_init_script("localStorage.setItem('nexus_v2_privacy','1')")
                pending = []
                page.route("**/api/accounts", lambda route: route.fulfill(json=view))
                page.route("**/api/accounts/*/sync", lambda route: pending.append(route))
                page.route("**/api/racer/tasks?*", lambda route: route.fulfill(json=dict(items=[task])))
                page.goto(origin + "/#/racer?zero_cu_t4=1")
                zero = page.locator(".zero-t4")
                retry = page.locator(".task-row")
                for area in (zero, retry):
                    expect(area).to_contain_text("T4 无权限")
                    expect(area).not_to_contain_text("private-zero")
                checks = page.get_by_role("button", name="立即重新核对", exact=True)
                expect(checks).to_have_count(2)
                with page.expect_request("**/api/accounts/*/sync"):
                    checks.last.click()
                expect(checks.first).to_be_disabled()
                pending[0].fulfill(status=503, json=dict(detail="private-zero 暂不可用"))
                expect(checks.first).to_be_enabled()
                expect(page.get_by_test_id("nexus-toast-stack")).to_contain_text("单号同步失败")
                expect(page.locator("body")).not_to_contain_text("private-zero")
                with page.expect_request("**/api/accounts/*/sync"):
                    checks.first.click()
                item["entitlements"].update(hardware_fresh=False, hardware_status="unavailable")
                pending[1].fulfill(json=dict(account=item, message="已同步"))
                expect(checks).to_have_count(0)
                expect(zero.get_by_label("零余额账号", exact=True)).to_be_enabled()
                expect(retry.get_by_role("button", name="重试", exact=True)).to_be_enabled()
            finally:
                context.close()

    def test_recheck_refreshes_only_the_target_account(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            target = add_account(api, headers, "sensitive-alias")
            view = api.get("/api/accounts", headers=headers).json()
            view["mode"] = "live"
            item = view["items"][0]
            checked = (datetime.now(timezone.utc) - timedelta(minutes=20)).isoformat()
            for single, width in ((False, 390), (True, 1440)):
                with self.subTest(single=single):
                    item.update(cli_managed=True, cli_web_oauth=False, entitlements=dict(
                        hardware_fresh=True, hardware_status="ok", hardware_checked_at=checked,
                        eligible_gpus=["T4"], ineligible_gpus=["H100"]))
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.add_init_script("localStorage.setItem('nexus_v2_privacy','1')")
                        pending = []
                        page.route("**/api/accounts", lambda route: route.fulfill(json=view))
                        page.route("**/api/accounts/*/sync", lambda route: pending.append(route))
                        page.goto(origin + "/#/racer?account=" + target + "&gpu=H100-80GB" + ("&single=1" if single else ""))
                        start = page.get_by_role("button", name="提交单次申请" if single else "启动并发抢卡", exact=True)
                        expect(start).to_be_disabled()
                        check = page.get_by_role("button", name="立即重新核对", exact=True)
                        expect(check).to_be_visible()
                        expect(page.locator("time[datetime='" + checked + "']")).to_be_visible()
                        with page.expect_request("**/api/accounts/*/sync"):
                            check.evaluate("el => { el.click(); el.click() }")
                        expect(check).to_be_disabled()
                        self.assertEqual([(r.request.method, r.request.url) for r in pending],
                                         [("POST", origin + "/api/accounts/" + target + "/sync")])
                        item["entitlements"].update(ineligible_gpus=[])
                        pending[0].fulfill(json=dict(account=item, message="sensitive-alias 已同步"))
                        expect(start).to_be_enabled()
                        expect(check).to_have_count(0)
                        expect(page.locator("body")).not_to_contain_text("sensitive-alias")
                        if not single:
                            expect(page.get_by_test_id("gpu-permission-note")).to_contain_text("待核对")
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                    finally:
                        context.close()

    def test_mixed_unavailable_accounts_are_explained_individually(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            for name in ("denied", "expired", "empty"):
                add_account(api, headers, name)
            view = api.get("/api/accounts", headers=headers).json()
            view["mode"] = "live"
            for item in view["items"]:
                item.update(cli_managed=True, cli_web_oauth=False)
                if item["alias"] == "denied":
                    item.update(entitlements=dict(hardware_status="ok", hardware_fresh=True,
                                hardware_checked_at=datetime.now(timezone.utc).isoformat(), ineligible_gpus=["H100"]))
                elif item["alias"] == "expired":
                    item.update(status="expired")
                else:
                    item.update(cu_balance=0, cu_balance_reported=True)
            context = login(browser, 390, origin, password)
            try:
                page = context.new_page()
                page.add_init_script("localStorage.setItem('nexus_v2_privacy','0')")
                page.route("**/api/accounts", lambda route: route.fulfill(json=view))
                page.goto(origin + "/#/racer?gpu=H100-80GB")
                expect(page.get_by_role("button", name="启动并发抢卡", exact=True)).to_be_disabled()
                for alias, reason in (("denied", "无权限"), ("expired", "需重新授权"), ("empty", "余额为 0")):
                    expect(page.locator(".account-choice").filter(has_text=alias)).to_contain_text(reason)
                expect(page.get_by_test_id("gpu-permission-note")).not_to_contain_text("所选账号均无")
                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
            finally:
                context.close()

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
                hardware_fresh=False, hardware_status="ok", ineligible_gpus=["H100"],
                hardware_checked_at=(datetime.now(timezone.utc) - timedelta(hours=3)).isoformat()))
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
