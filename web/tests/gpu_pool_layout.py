"""显卡池多种节点与筛选操作的隔离浏览器验收。"""

import sys
import unittest
from datetime import datetime, timedelta, timezone
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


def sample():
    now = datetime.now(timezone.utc)

    def ago(minutes):
        return (now - timedelta(minutes=minutes)).isoformat()

    accounts, cards, models = [], [], []
    for alias, model, kind, region, used, load, heat, age, balance in [
        ("A6", "OpenUncensored/Qwen4-35B-A3B-Uncensored", "chat", "日本", 90, 61, 44, 308, 845.65),
        ("A2", "MiniMaxAI/MiniMax-H3", "video", "韩国", 46.9, 35, 30, 754, 2046.13),
    ]:
        accounts.append(dict(id=alias, alias=alias, cu_balance=balance, cu_balance_reported=True,
                             cu_balance_observed=balance, cu_balance_observed_at=ago(6), cli_managed=True))
        card = dict(id="node-race-"+alias, name=f"竞速胜出 G4-Blackwell-96GB（{alias}）",
                    account_id=alias, account_alias=alias, cu_per_hour=12.35, source_type="colab",
                    allocated_region=region, mode="live", gpu_type="G4-Blackwell-96GB",
                    status="running", created_at=ago(age), idle_seconds=0,
                    gpu_util_percent=load, gpu_temperature_c=heat, vram_total_gb=95.6, vram_used_gb=used,
                    keep_alive_enabled=True, keep_alive_count=age//5, keep_alive_interval_seconds=300)
        cards.append(card)
        models.append(dict(id="deployment-"+alias, node_id=card["id"], status="running",
                           model_name=model, tuning_protocol="openai-"+kind))
    cards.append(dict(id="own", name="渲染工作站", status="running", mode="live", source_type="ssh",
                      disk_total_gb=512, disk_used_gb=137.4, last_heartbeat_at=ago(2),
                      gpu_type="RTX 4090", vram_total_gb=24, vram_used_gb=3.7, gpu_util_percent=13,
                      gpu_temperature_c=36, cu_per_hour=0, created_at=ago(782)))
    cards.append(dict(id="pending", name="待核对的测试卡", status="stopped", source_type="colab",
                      account_id="A6", account_alias="A6", mode="live", gpu_type="L4-24GB",
                      verified_stopped=False, created_at=ago(110), cu_per_hour=4.82, idle_seconds=0))
    return accounts, cards, models


def fixture(page, origin, data):
    accounts, cards, models = data
    active = [n for n in cards if n["status"] == "running"]
    stats = dict(mode="live", running_nodes=len(active), total_nodes=len(cards),
                 ssh_nodes=sum(n["source_type"] == "ssh" for n in cards),
                 total_vram_gb=sum(n["vram_total_gb"] for n in active),
                 used_vram_gb=sum(n["vram_used_gb"] for n in active),
                 total_burn_rate_per_hour=sum(n["cu_per_hour"] for n in active), active_billing_nodes=2)
    responses = {
        "/api/accounts": dict(mode="live", items=accounts),
        "/api/pool/nodes": dict(items=cards, total=len(cards), stats=stats),
        "/api/recipes/deployments": dict(items=models, total=len(models), running_count=len(models)),
    }
    issues = []
    page.on("pageerror", lambda error: issues.append(type(error).__name__))
    page.on("console", lambda msg: issues.append(msg.type) if msg.type == "error" else None)

    def route(r):
        path = urlsplit(r.request.url).path
        if not r.request.url.startswith(origin + "/") or r.request.method != "GET":
            issues.append(r.request.method)
            r.abort()
        elif path in responses:
            r.fulfill(json=responses[path])
        else:
            r.continue_()

    page.route("**/*", route)
    return issues


def check_unconfirmed_actions(page, card):
    # 待复核卡不能直接移除。单独的强制移除仅针对本地记录，并要求再次确认。
    expect(card.get_by_role("button", name="移除", exact=True)).to_have_count(0)
    card.get_by_role("button", name="强制移除", exact=True).click()
    dialog = page.get_by_role("dialog")
    expect(dialog).to_contain_text("此操作不会向云端发送停机请求")
    expect(dialog.get_by_role("checkbox")).not_to_be_checked()
    expect(dialog.get_by_role("button", name="确认强制移除", exact=True)).to_be_disabled()
    dialog.get_by_role("button", name="取消", exact=True).click()
    expect(dialog).to_be_hidden()


class PoolLayoutTest(unittest.TestCase):
    def test_reconcile_only_selected_cloud_card(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        page = ctx.new_page()
                        data = sample()
                        nodes = data[1]
                        nodes[0].update(id="node-colab-import", name="外部纳管卡", colab_endpoint="sample-ep",
                                        remote_observed_at=nodes[0]["created_at"], remote_models=["Example/Model"])
                        nodes[1]["status"] = "warm"
                        nodes.append(dict(nodes[-1], id="closed", name="已核实停止", verified_stopped=True,
                                          can_clear_stopped_gpu=True))
                        nodes.append(dict(nodes[0], id="node-orphan-test", name="游离云卡", status="orphan"))
                        issues = fixture(page, origin, data)
                        calls = []
                        target = origin + "/api/pool/nodes/node-colab-import/reconcile"

                        def reconcile(route):
                            calls.append((route.request.method, route.request.post_data))
                            if len(calls) == 1:
                                route.fulfill(json=dict(online=True, removed=False, message="云端仍在线"))
                            else:
                                nodes.pop(0)
                                route.fulfill(json=dict(online=False, removed=True, message="已清理过期记录"))

                        page.route(target, reconcile)
                        page.goto(origin + "/#/gpu-pool")
                        cards = page.locator(".gpu-node")
                        expect(cards).to_have_count(6)
                        button = cards.first.get_by_role("button", name="核对并清理", exact=True)
                        expect(button).to_be_visible(timeout=1500)
                        for i in (1, 3, 5):
                            expect(cards.nth(i).get_by_role("button", name="核对并清理")).to_be_visible()
                        for i in (2, 4):
                            expect(cards.nth(i).get_by_role("button", name="核对并清理")).to_have_count(0)
                        expect(cards.nth(4).get_by_role("button", name="移除")).to_be_visible()
                        with page.expect_response(origin + "/api/pool/nodes", timeout=3000):
                            button.evaluate("el => { el.click(); el.click() }")
                        expect(page.get_by_text("显卡仍在线", exact=True)).to_be_visible()
                        expect(cards.first).to_contain_text("外部纳管卡")
                        expect(cards.first.get_by_role("button", name="释放显卡")).to_be_visible()
                        self.assertEqual(calls, [("POST", None)])
                        button.click()
                        expect(cards).to_have_count(5)
                        expect(page.locator(".gpu-node").filter(has_text="外部纳管卡")).to_have_count(0)
                        self.assertEqual(calls, [("POST", None)] * 2)
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth<=innerWidth+1"))
                        self.assertFalse(issues)
                    finally:
                        ctx.close()

    def test_release_error_reloads_stale_card(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            ctx = login(browser, 390, origin, password)
            try:
                page = ctx.new_page()
                data = sample()
                issues = fixture(page, origin, data)
                calls = []

                def already_removed(route):
                    calls.append(route.request.method)
                    data[1].pop()
                    route.fulfill(status=404, json={"detail": "节点不存在"})

                page.route(origin + "/api/pool/nodes/pending/stop", already_removed)
                page.goto(origin + "/#/gpu-pool")
                cards = page.locator(".gpu-node")
                expect(cards).to_have_count(4)
                cards.last.get_by_role("button", name="重试释放").click()
                dialog = page.get_by_role("dialog")
                dialog.get_by_role("button", name="重试释放").click()
                expect(cards).to_have_count(3, timeout=2500)
                expect(dialog).not_to_be_visible()
                self.assertEqual(calls, ["POST"])
                # Chromium 会为预设的 404 记录一次网络错误。
                self.assertIn(issues, [[], ["error"]])
            finally:
                ctx.close()

    def test_reconcile_unconfirmed_card_keeps_billing_warning(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            ctx = login(browser, 1440, origin, password)
            try:
                page = ctx.new_page()
                data = sample()
                issues = fixture(page, origin, data)
                page.route(origin + "/api/pool/nodes/pending/reconcile",
                           lambda r: r.fulfill(status=502, json={"detail": "暂未确认停费"}))
                page.goto(origin + "/#/gpu-pool")
                card = page.locator(".gpu-node").filter(has_text="待核对的测试卡")
                with page.expect_response(origin + "/api/pool/nodes", timeout=3000):
                    card.get_by_role("button", name="核对并清理").click()
                expect(page.get_by_text("显卡核对未确认，仍可能计费", exact=True)).to_be_visible()
                expect(page.get_by_text("前往「我的在线模型」点击刷新探活", exact=False)).to_have_count(0)
                expect(card.get_by_role("button", name="重试释放")).to_be_enabled()
                check_unconfirmed_actions(page, card)
                self.assertIn(issues, [[], ["error"]])
            finally:
                ctx.close()

    def test_find_card_and_review_actions(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1920, 1624, 390, 375):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        page = ctx.new_page()
                        if width == 375:
                            page.add_init_script("localStorage.setItem('nexus_v2_font_scale', '125')")
                        issues = fixture(page, origin, sample())
                        page.goto(origin + "/#/gpu-pool")
                        cards = page.locator(".gpu-node")
                        expect(cards).to_have_count(4)
                        expect(cards.first).to_contain_text("Qwen4")
                        if width >= 1624:
                            heights = [card.locator(".account-points").bounding_box()["y"]
                                       for card in (cards.first, cards.nth(1))]
                            self.assertAlmostEqual(*heights, delta=1, msg="相邻长短模型名下的账号读数应对齐")
                        search = page.get_by_role("searchbox", name="搜索显卡")
                        expect(search).to_be_visible(timeout=1200)
                        for term in ("minimax", "韩国", "a2"):
                            search.fill(term)
                            expect(cards).to_have_count(1)
                            expect(cards.first).to_contain_text("MiniMax-H3")
                        expect(cards.first.get_by_role("group", name="账号与续航")).to_contain_text("2,046.13 计算单元")
                        expect(cards.first.get_by_role("progressbar", name="显存占用率")).to_have_attribute("aria-valuenow", "49")
                        expect(page.get_by_role("button", name="全部在线卡一键心跳（1）")).to_be_visible()
                        search.press("Escape")
                        expect(cards).to_have_count(4)
                        expect(cards.first).to_contain_text("距自动销卡还剩")
                        expect(cards.nth(2)).not_to_contain_text("计算点")
                        expect(cards.nth(2)).to_contain_text("137.4 / 512.0 GB")
                        expect(cards.nth(3).get_by_role("progressbar")).to_have_count(0)
                        for index in (0, 1, 2, 3):
                            card = cards.nth(index)
                            self.assertTrue(card.evaluate("e => e.scrollWidth <= e.clientWidth+1"))
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth+1"))
                        cards.first.get_by_role("button", name="编辑节点名称与备注").click()
                        expect(page.get_by_role("dialog").get_by_label("节点展示名称")).to_have_value(sample()[1][0]["name"])
                        page.keyboard.press("Escape")
                        page.get_by_role("button", name="异常待复核", exact=True).click()
                        expect(cards).to_have_count(1)
                        expect(cards.first.get_by_role("button", name="重试释放")).to_be_visible()
                        check_unconfirmed_actions(page, cards.first)
                        page.get_by_role("button", name="自有主机", exact=True).click()
                        expect(cards).to_have_count(0)
                        page.get_by_role("button", name="重置筛选").click()
                        expect(cards).to_have_count(4)
                        self.assertEqual(issues, [])
                    finally:
                        ctx.close()


    def test_dialog_validation_and_filtered_commands(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        page = ctx.new_page()
                        page.set_default_timeout(4000)
                        data = sample()
                        data[1].append(dict(data[1][-1], id="closed", name="已释放", verified_stopped=True,
                                            can_clear_stopped_gpu=True, account_id="A2", account_alias="A2"))
                        issues = fixture(page, origin, data)
                        page.goto(origin + "/#/gpu-pool?account=A6")
                        cards = page.locator(".gpu-node")
                        expect(cards).to_have_count(2)
                        clear = page.get_by_role("button", name="清除已停止显卡（0）")
                        expect(clear).to_be_disabled()
                        page.get_by_role("button", name="清除账号节点筛选").click()
                        expect(cards).to_have_count(5)
                        dialog = page.get_by_role("dialog")
                        page.get_by_role("button", name="清除已停止显卡（1）").click()
                        expect(dialog).to_contain_text("1 条")
                        page.keyboard.press("Escape")
                        cards.first.get_by_role("button", name="重置显卡").click()
                        expect(dialog).to_contain_text("Qwen4")
                        expect(dialog.get_by_role("checkbox")).not_to_be_checked()
                        dialog.get_by_role("checkbox").check()
                        dialog.get_by_role("button", name="取消").click()
                        cards.first.get_by_role("button", name="重置显卡").click()
                        expect(dialog.get_by_role("checkbox")).not_to_be_checked()
                        page.keyboard.press("Escape")
                        cards.first.get_by_role("button", name="释放显卡").click()
                        expect(dialog).to_contain_text("Qwen4")
                        page.keyboard.press("Escape")
                        cards.first.get_by_role("button", name="编辑节点名称与备注").click()
                        dialog.get_by_label("节点展示名称").fill("   ")
                        dialog.get_by_role("button", name="保存更改").click()
                        expect(dialog.get_by_role("alert")).to_contain_text("不能为空")
                        page.keyboard.press("Escape")
                        page.get_by_role("button", name="纳管自有主机", exact=True).click()
                        dialog.get_by_role("button", name="确认纳管主机").click()
                        expect(dialog.locator("#ssh-name")).to_have_attribute("aria-invalid", "true")
                        dialog.locator("#ssh-auth").select_option("password")
                        expect(dialog.locator("#ssh-credential")).to_have_attribute("type", "password")
                        page.keyboard.press("Escape")
                        expect(dialog).not_to_be_visible()
                        self.assertFalse(issues)
                    finally:
                        ctx.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
