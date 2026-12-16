"""使用临时演练服务核对账号权益、筛选、快捷申请和手动确认套餐。"""

import re
import sys
import unittest
from datetime import datetime, timedelta, timezone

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
    def test_manual_sync_cooldown_across_pages(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            view = eligibility_summary(api, headers)
            target = view["items"][0]
            context = login(browser, 390, origin, password)
            try:
                page = context.new_page()
                page.clock.install()
                pending = []
                page.route(origin + "/api/accounts", lambda route: route.fulfill(json=view))
                page.route(origin + "/api/accounts/*/sync", lambda route: pending.append(route))
                page.goto(origin + "/#/accounts")
                cards = page.locator(".account-card")
                check = cards.first.locator(".hardware-recheck button")
                with page.expect_request("**/api/accounts/*/sync"):
                    check.click()
                pending[0].fulfill(json=dict(account=target, message="已同步"))
                expect(check).to_have_text(re.compile(r"^([12]\d|30) 秒后核对$"))
                expect(check).to_be_disabled()
                expect(cards.first.locator(".action-group button").nth(1)).to_be_disabled()
                expect(cards.nth(1).get_by_role("button", name="同步", exact=True)).to_be_enabled()
                cards.first.get_by_role("button", name="查看账号权益").click()
                expect(page.get_by_role("dialog").locator(".hardware-recheck button")).to_be_disabled()
                page.keyboard.press("Escape")
                page.evaluate("id => location.hash = '/racer?account=' + id + '&gpu=H100-80GB&single=1'", target["id"])
                recheck = page.locator(".hardware-recheck button").first
                expect(page.get_by_role("button", name="提交单次申请", exact=True)).to_be_visible()
                expect(recheck).to_be_disabled()
                self.assertEqual(len(pending), 1)
                page.evaluate("location.hash = '/accounts'")
                expect(check).to_be_disabled()
                page.reload()
                recheck = check
                with page.expect_request("**/api/accounts/*/sync"):
                    recheck.click()
                pending[1].fulfill(status=429, headers={"Retry-After": "7"}, json=dict(detail="请稍后重试"))
                expect(recheck).to_have_text("7 秒后核对")
                expect(recheck).to_be_disabled()
                page.clock.fast_forward(3000)
                expect(recheck).to_have_text(re.compile(r"^[34] 秒后核对$"))
                page.clock.fast_forward(4000)
                expect(recheck).to_have_text("立即重新核对")
                expect(recheck).to_be_enabled()
                self.assertEqual(len(pending), 2)
                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
            finally:
                context.close()

    def test_recheck_denial_and_expired_inventory(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            view = eligibility_summary(api, headers)
            restricted, stale, mixed = view["items"][:3]
            now = datetime.now(timezone.utc)
            checked = (now - timedelta(minutes=42)).isoformat()
            restricted["entitlements"].update(hardware_checked_at=checked)
            stale["entitlements"].update(hardware_checked_at=(now - timedelta(hours=3)).isoformat(),
                                         hardware_fresh=False, ineligible_gpus=["H100"])
            mixed.update(status="expired", cu_balance=0, cu_balance_reported=True)
            mixed["entitlements"].update(hardware_status="ok", hardware_fresh=True, ineligible_gpus=["H100"])
            context = login(browser, 390, origin, password)
            try:
                page = context.new_page()
                pending = []
                page.route(origin + "/api/accounts", lambda route: route.fulfill(json=view))
                page.route(origin + "/api/accounts/*/sync", lambda route: pending.append(route))
                page.goto(origin + "/#/accounts")
                cards = page.locator(".account-card")
                expect(cards).to_have_count(5)
                locked = cards.first.locator(".account-tiers button").filter(has_text="H100")
                expect(locked).to_be_disabled()
                expect(cards.nth(1)).to_contain_text("权限待更新")
                expect(cards.nth(1).locator(".account-tiers button").filter(has_text="H100")).to_be_enabled()
                cards.nth(1).get_by_role("button", name="查看账号权益").click()
                detail = page.get_by_role("dialog", name="账号权益")
                expect(detail).to_contain_text("仍可尝试申请")
                expect(detail).not_to_contain_text("无权限 GPU")
                page.keyboard.press("Escape")
                for reason in ("需重新授权", "余额为零", "H100 无权限"):
                    expect(cards.nth(2)).to_contain_text(reason)
                expect(cards.first.locator("time").filter(has_text="-")).to_have_attribute("datetime", checked)
                check = cards.first.get_by_role("button", name="立即重新核对", exact=True)
                with page.expect_request("**/api/accounts/*/sync"):
                    check.evaluate("el => { el.click(); el.click() }")
                expect(check).to_be_disabled()
                expect(cards.first.get_by_role("button", name="同步", exact=True)).to_be_disabled()
                self.assertEqual([r.request.method for r in pending], ["POST"])
                self.assertEqual(pending[0].request.url, origin + "/api/accounts/" + restricted["id"] + "/sync")
                restricted["entitlements"].update(eligible_gpus=["T4"], ineligible_gpus=[])
                pending[0].fulfill(json=dict(account=restricted, message="已同步"))
                expect(locked).to_be_enabled()
                expect(check).to_have_count(0)
                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth+1"))
            finally:
                context.close()

    def test_plan_projection_evidence_and_filters(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            view = eligibility_summary(api, headers)
            ent = [item["entitlements"] for item in view["items"]]
            next_at = "2027-01-08T19:15:00Z"
            ent[0].update(plan_confidence="manual", plan_status="manual",
                          plan_reason="到账记录与手动标注不一致，保留手动套餐。")
            ent[1].update(plan_confidence="high", plan_status="recurring", matched_months=2,
                          plan_reason="连续两个月的到账记录与此套餐吻合。",
                          next_grant_at=next_at, next_grant_cu=1000, plan_evidence=[
                              dict(observed_at="2026-12-08T19:15:00Z", net_cu=974.25, usage_cu=21.75,
                                   expired_cu=4, estimated_cu=1000, usage_estimated=False),
                              dict(observed_at="2026-11-08T19:10:00Z", net_cu=996.5, usage_cu=3.5,
                                   expired_cu=0, estimated_cu=1000, usage_estimated=False),
                              dict(observed_at="2026-10-08T19:10:00Z", net_cu=193.5, usage_cu=6.5,
                                   expired_cu=0, estimated_cu=200, usage_estimated=True),
                          ])
            ent[2].update(plan_confidence="initial", plan_status="upgraded", suggested_plan="pro",
                          plan_reason="本次到账比上月多。")
            ent[3].clear()
            ent[3].update(google_ai_source="unknown", plan_confidence="unknown", plan_status="overdue",
                          plan_reason="已过预计日期，未发现新到账。", plan_evidence=ent[1]["plan_evidence"])
            ent[4].update(plan_confidence="unknown", plan_status="insufficient", plan_reason="缺少历史账单。")
            for width in (1440, 390, 320):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        page = ctx.new_page()
                        page.set_default_timeout(4000)
                        errors = []
                        page.on("pageerror", lambda e: errors.append(type(e).__name__))
                        if width == 1440:
                            page.add_init_script("localStorage.setItem('nexus_v2_theme','light')")
                        if width == 320:
                            page.add_init_script("localStorage.setItem('nexus_v2_font_scale','135')")
                        page.route(origin + "/api/accounts", lambda route: route.fulfill(json=view))
                        page.goto(origin + "/#/accounts")
                        cards = page.locator(".account-card")
                        expect(cards).to_have_count(5)
                        high = cards.nth(1)
                        expect(high).to_contain_text("高可信推测", timeout=1500)
                        expect(high).not_to_contain_text("预计下次到账")
                        expect(high).not_to_contain_text("974.25")
                        expect(cards.nth(2)).to_contain_text("初步推测")
                        expect(cards.nth(3)).to_contain_text("待核对")
                        heights = cards.evaluate_all("els => els.map(el => el.offsetHeight)")
                        trigger = high.get_by_role("button", name="查看账号权益")
                        trigger.click()
                        dialog = page.get_by_role("dialog", name="账号权益")
                        expect(dialog).to_contain_text("高可信推测")
                        expect(dialog).to_contain_text("匹配 2 个月")
                        expect(dialog).to_contain_text("识别依据")
                        expect(dialog).to_contain_text(ent[1]["plan_reason"])
                        expect(dialog).not_to_contain_text(ent[1]["suggestion_reason"])
                        forecast = dialog.get_by_label("预计下次到账", exact=True)
                        expect(forecast).to_contain_text("1,000 CU")
                        expect(forecast.locator("time")).to_have_attribute("datetime", next_at)
                        local = page.evaluate("iso => new Date(iso).toLocaleString('sv-SE').slice(0,16)", next_at)
                        expect(forecast).to_contain_text(local)
                        evidence = dialog.locator("details").filter(has_text="账单明细")
                        evidence.locator("summary").press("Enter")
                        rows = evidence.get_by_role("listitem")
                        expect(rows).to_have_count(3)
                        for text in ("余额净变动 974.25", "消耗 21.75", "到期 4", "估算到账 1,000 CU"):
                            expect(rows.first).to_contain_text(text)
                        expect(rows.last).to_contain_text("估算消耗 6.5")
                        expect(rows.nth(1)).not_to_contain_text("到期")
                        self.assertTrue(dialog.locator(".modal-body-scroll").evaluate("el => el.scrollWidth <= el.clientWidth + 1"))
                        self.assertEqual(heights, cards.evaluate_all("els => els.map(el => el.offsetHeight)"))
                        page.keyboard.press("Escape")
                        expect(trigger).to_be_focused()
                        for index, status in ((0, "手动标注"), (2, "可能升级"), (3, "待核对"), (4, "套餐待确认")):
                            cards.nth(index).get_by_role("button", name="查看账号权益").click()
                            expect(dialog).to_contain_text(status)
                            expect(dialog).to_contain_text(ent[index]["plan_reason"])
                            expect(dialog.get_by_label("预计下次到账", exact=True)).to_contain_text("暂无法预计")
                            page.keyboard.press("Escape")
                        plan_filter = page.get_by_label("按 Google AI 套餐筛选", exact=True)
                        plan_filter.select_option("suggested")
                        expect(cards).to_have_count(2)
                        for value, label in (("pro", "手动"), ("high", "高可信推测"), ("initial", "初步推测"),
                                             ("review", "待核对"), ("unknown", "套餐待确认")):
                            plan_filter.select_option(value)
                            expect(cards).to_have_count(1)
                            expect(cards.first).to_contain_text(label)
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                        self.assertEqual(errors, [])
                    finally:
                        ctx.close()

    def test_manual_forecast_privacy_and_conflicting_history(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            view = eligibility_summary(api, headers)
            owner = view["items"][0]
            owner.update(alias="模拟手动套餐账号")
            owner["entitlements"].update(plan_status="manual", plan_confidence="manual",
                                         plan_reason=f'{owner["alias"]} {owner["email"]} 与账单一致。',
                                         next_grant_at="2027-01-01T02:00:00Z", next_grant_cu=200)
            for item, status in zip(view["items"][1:], ("stale", "ambiguous")):
                item["entitlements"] = dict(google_ai_source="unknown", plan_status=status, plan_confidence="unknown",
                                            plan_reason="请在订阅页核对。")
            ctx = login(browser, 390, origin, password)
            try:
                page = ctx.new_page()
                page.add_init_script("localStorage.setItem('nexus_v2_privacy','1')")
                page.route(origin + "/api/accounts", lambda route: route.fulfill(json=view))
                page.goto(origin + "/#/accounts")
                cards = page.locator(".account-card")
                cards.first.get_by_role("button", name="查看账号权益").click()
                dialog = page.get_by_role("dialog", name="账号权益")
                expect(dialog).to_contain_text("手动标注")
                expect(dialog).to_contain_text("与账单一致")
                expect(dialog).not_to_contain_text(owner["alias"])
                expect(dialog).not_to_contain_text(owner["email"])
                expect(dialog.get_by_label("预计下次到账", exact=True)).to_contain_text("200 CU")
                page.keyboard.press("Escape")
                page.get_by_label("按 Google AI 套餐筛选", exact=True).select_option("review")
                expect(cards).to_have_count(2)
                expect(cards.first).to_contain_text("记录过旧")
                expect(cards.last).to_contain_text("记录有歧义")
                cards.last.get_by_role("button", name="查看账号权益").click()
                expect(dialog.get_by_label("预计下次到账", exact=True)).to_contain_text("暂无法预计")
                expect(dialog).to_contain_text("请在订阅页核对")
            finally:
                ctx.close()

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
                        expect(second.locator(".account-tiers button").filter(has_text="A100-40G")).to_be_enabled()
                        expect(second.locator(".account-tiers button").filter(has_text="A100-80G")).to_be_enabled()
                        expect(second.locator(".account-tiers button").filter(has_text="H100")).to_be_enabled()
                        expect(cards.nth(2)).to_contain_text("同步失败")
                        expect(cards.nth(2)).to_contain_text("套餐待确认")
                        expect(cards.nth(2).locator(".account-tiers button").filter(has_text="H100")).to_be_enabled()
                        expect(cards.nth(3).locator(".lead-action")).to_be_enabled()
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
