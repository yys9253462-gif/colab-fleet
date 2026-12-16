"""使用临时演练服务核对账号权益、筛选、快捷申请和手动确认套餐。"""

import sys
import unittest
from datetime import datetime, timezone

from playwright.sync_api import expect

from browser_simulation import login, simulation


def add_account(api, headers, alias):
    res = api.post("/api/accounts", headers=headers, data={
        "alias": alias, "email": f"{alias}@example.invalid", "tier": "free", "role": "compute", "cu_balance": 2000,
    })
    assert res.ok
    return res.json()["id"]


def eligibility_summary(api, headers):
    for i in range(5):
        add_account(api, headers, f"sample{i}")
    view = api.get("/api/accounts", headers=headers).json()
    view["mode"] = "live"
    checked = datetime.now(timezone.utc).isoformat()
    for i, item in enumerate(view["items"]):
        item.update(alias=f"A{i}", cli_managed=True, recommended_gpu="H100-80GB")
        item["entitlements"] = dict(
            hardware_status="ok", hardware_fresh=True, hardware_checked_at=checked,
            subscription_status="api_disabled", google_ai_source="unknown",
            eligible_gpus=["T4", "L4", "A100", "G4", "H100"], eligible_tpus=["V6E1", "V5E1"],
        )
    ent = [item["entitlements"] for item in view["items"]]
    ent[0].update(ineligible_gpus=["H100"], google_ai_plan="pro", google_ai_source="manual", monthly_cu=200)
    ent[1].update(eligible_gpus=["H100"], subscription_tier="pro_plus", subscription_status="ok",
                  subscription_checked_at=checked, suggested_plan="ultra_5x", suggestion_reason="测试发放记录")
    ent[2].update(eligible_gpus=[], hardware_status="unavailable", hardware_fresh=False)
    ent[3].update(eligible_gpus=[], google_ai_plan="ultra_20x", google_ai_source="official", monthly_cu=2000)
    ent[4].update(eligible_gpus=None, ineligible_gpus=["G4"])
    return view


class AccountEntitlementsTest(unittest.TestCase):
    def test_official_access_filters_and_unknowns(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            view = eligibility_summary(api, headers)
            for width in (1440, 1720, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.set_default_timeout(5000)
                        page.add_init_script("localStorage.setItem('nexus_v2_privacy', '0')")
                        if width == 390:
                            page.add_init_script("localStorage.setItem('nexus_v2_theme', 'dark')")
                        errors = []
                        page.on("pageerror", lambda _: errors.append("脚本异常"))
                        page.route(origin + "/api/accounts", lambda route: route.fulfill(json=view))
                        page.goto(origin + "/#/accounts")
                        cards = page.locator(".account-card")
                        expect(cards).to_have_count(5)
                        first = cards.nth(0)
                        expect(first).to_contain_text("Google AI Pro")
                        expect(first).to_contain_text("手动")
                        expect(first.locator(".account-tiers button").filter(has_text="H100")).to_be_disabled()
                        expect(first.locator(".recommended")).to_have_count(0)
                        expect(first.locator(".account-tiers button").filter(has_text="A100-80G")).to_be_enabled()
                        trigger = first.get_by_role("button", name="查看账号权益")
                        expect(trigger).to_be_visible()
                        expect(first).not_to_contain_text("未启用")
                        before = cards.evaluate_all("els => els.map(el => el.offsetHeight)")
                        tier_buttons = first.locator(".account-tiers button")
                        rows = tier_buttons.evaluate_all("els => new Set(els.map(el => el.offsetTop)).size")
                        self.assertEqual(rows, 2 if width == 390 else 1)
                        if width > 390:
                            self.assertTrue(tier_buttons.evaluate_all(
                                "els => els.every(el => el.scrollWidth <= el.clientWidth + 1)"))
                        trigger.click()
                        rights = page.get_by_role("dialog", name="账号权益")
                        expect(rights).to_contain_text("200 CU/月")
                        expect(rights).to_contain_text("未启用")
                        expect(rights).not_to_contain_text("免费版")
                        expect(rights).to_contain_text("V6E1")
                        expect(rights).to_contain_text("上次同步")
                        expect(rights).to_contain_text("无权限")
                        self.assertEqual(before, cards.evaluate_all("els => els.map(el => el.offsetHeight)"))
                        page.keyboard.press("Escape")
                        expect(rights).to_have_count(0)
                        expect(trigger).to_be_focused()
                        second = cards.nth(1)
                        expect(second).to_contain_text("推测")
                        second.get_by_role("button", name="查看账号权益").click()
                        expect(rights).to_contain_text("Colab Pro+")
                        expect(rights).to_contain_text("测试发放记录")
                        rights.get_by_role("button", name="关闭弹窗").click()
                        expect(rights).to_have_count(0)
                        expect(second.locator(".account-tiers button").filter(has_text="A100-40G")).to_be_disabled()
                        expect(second.locator(".account-tiers button").filter(has_text="A100-80G")).to_be_disabled()
                        expect(second.locator(".account-tiers button").filter(has_text="H100")).to_be_enabled()
                        expect(cards.nth(2)).to_contain_text("同步失败")
                        expect(cards.nth(2)).to_contain_text("套餐待确认")
                        expect(cards.nth(2).locator(".account-tiers button").filter(has_text="H100")).to_be_enabled()
                        expect(cards.nth(3).locator(".lead-action")).to_be_disabled()
                        expect(cards.nth(3).locator(".plan-name")).to_contain_text("官方")
                        expect(cards.nth(4).locator(".account-tiers button").filter(has_text="G4")).to_be_disabled()
                        expect(cards.nth(4).locator(".account-tiers button").filter(has_text="L4")).to_be_enabled()
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                        gpu_filter = page.get_by_label("按 GPU 申请资格筛选", exact=True)
                        plan_filter = page.get_by_label("按 Google AI 套餐筛选", exact=True)
                        gpu_filter.select_option("H100")
                        expect(cards).to_have_count(1)
                        expect(cards.first).to_contain_text("A1")
                        plan_filter.select_option("ultra_5x")
                        expect(cards).to_have_count(0)  # 推测不会并入已确认的套餐。
                        page.get_by_role("button", name="重置", exact=True).click()
                        expect(cards).to_have_count(5)
                        plan_filter.select_option("ultra_20x")
                        expect(cards).to_have_count(1)
                        expect(cards.first).to_contain_text("A3")
                        self.assertEqual(errors, [])
                    finally:
                        context.close()

    def test_rights_size_privacy_and_navigation(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            view = eligibility_summary(api, headers)
            view["items"][0]["alias"] = "特殊隐私账号的别名"
            view["items"][4].update(role="storage")
            view["items"][1]["entitlements"] = {}
            view["items"][1].update(recommended_gpu="T4-16GB", active_gpu_count=1)
            for width in (320, 375, 768, 1440, 1720):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        page = ctx.new_page()
                        page.add_init_script("localStorage.setItem('nexus_v2_privacy','1')")
                        if width == 320:
                            page.add_init_script("localStorage.setItem('nexus_v2_font_scale','135')")
                        page.route(origin + "/api/accounts", lambda route: route.fulfill(json=view))
                        page.goto(origin + "/#/accounts")
                        cards = page.locator(".account-card")
                        expect(cards).to_have_count(5)
                        expect(cards.nth(4).get_by_role("button", name="查看账号权益")).to_have_count(0)
                        trigger = cards.first.get_by_role("button", name="查看账号权益")
                        expect(trigger).to_be_visible(timeout=2000)
                        self.assertNotIn("隐私账号", trigger.get_attribute("aria-label"))
                        if width >= 1440:
                            heights = cards.locator(".account-tiers").evaluate_all("els => els.map(el => el.offsetHeight)")
                            self.assertEqual(heights[0], heights[1])
                        trigger.focus()
                        page.keyboard.press("Enter")
                        dialog = page.get_by_role("dialog", name="账号权益")
                        expect(dialog).to_be_visible()
                        expect(dialog).not_to_contain_text("特殊隐私账号的别名")
                        expect(dialog).not_to_contain_text("sample0@example.invalid")
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                        self.assertTrue(dialog.locator(".modal-body-scroll").evaluate("el => el.scrollWidth <= el.clientWidth + 1"))
                        page.keyboard.press("Escape")
                        expect(trigger).to_be_focused()
                        expect(cards.first.locator(".account-tiers button").filter(has_text="T4")).to_be_enabled()
                    finally:
                        ctx.close()

    def test_manual_plan_persists_and_clears(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            owner = add_account(api, headers, "owner")
            ctx = login(browser, 390, origin, password)
            try:
                page = ctx.new_page()
                page.set_default_timeout(5000)
                page.goto(origin + "/#/accounts")
                card = page.locator(".account-card").first
                for value in ("ultra_20x", "auto"):
                    card.get_by_role("button", name="编辑", exact=True).click()
                    dialog = page.get_by_role("dialog")
                    field = dialog.get_by_label("Google AI 套餐", exact=True)
                    expect(field).to_have_value("auto" if value == "ultra_20x" else "ultra_20x")
                    field.select_option(value)
                    with page.expect_response(lambda r: r.request.method == "PATCH" and r.url == origin + "/api/accounts/" + owner) as save:
                        dialog.get_by_role("button", name="保存账号", exact=True).click()
                    self.assertTrue(save.value.ok)
                    self.assertEqual(save.value.request.post_data_json, {"google_ai_plan": value})
                    expect(dialog).to_have_count(0)
                    page.reload()
                    expect(card).to_be_visible()
                    if value == "auto":
                        expect(card).not_to_contain_text("Google AI Ultra 20x")
                    else:
                        expect(card).to_contain_text("Google AI Ultra 20x")
                        card.get_by_role("button", name="查看账号权益").click()
                        expect(dialog).to_contain_text("2,000 CU/月")
                        dialog.get_by_role("button", name="设置套餐").click()
                        expect(dialog).to_have_count(1)
                        expect(dialog.get_by_label("Google AI 套餐", exact=True)).to_have_value("ultra_20x")
                        page.keyboard.press("Escape")
                        expect(dialog).to_have_count(0)
                    self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
            finally:
                ctx.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
