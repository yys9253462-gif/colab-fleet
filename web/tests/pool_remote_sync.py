"""仅用隔离接口校验异地登录后的自动展示，不使用账号、远端节点或手动快照。"""
from datetime import datetime, timedelta, timezone
from pathlib import Path
import re
import sys
import unittest
from playwright.sync_api import expect
from browser_simulation import login, simulation


class RemoteNodeSyncTest(unittest.TestCase):
    def test_auto_sync_in_both_views(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            self.assertEqual(api.get("/api/health").json()["mode"], "simulation")
            pool = api.get("/api/pool/nodes", headers=headers).json()
            accounts = api.get("/api/accounts", headers=headers).json()
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for view in ("gpu-pool", "deployments"):
                        with self.subTest(width=width, view=view):
                            page = context.new_page()
                            try:
                                self.check(page, view, origin, pool, accounts)
                            finally:
                                page.close()
                finally:
                    context.close()
        self.assertFalse(Path(data).exists())

    def check(self, page, view, origin, pool, accounts):
        now = datetime.now(timezone.utc).replace(microsecond=0)

        def ago(minutes):
            return (now - timedelta(minutes=minutes)).isoformat()

        node = dict(id="node-colab-import", name="外部云卡", account_id="account-new", mode="live",
                    status="running", source_type="colab", colab_endpoint="fixture-ep",
                    gpu_type="G4", vram_total_gb=96, vram_used_gb=50, gpu_util_percent=28,
                    cu_per_hour=12.35, idle_seconds=0, keep_alive_count=0, created_at=ago(1),
                    remote_observed_at=ago(0), remote_models=["Example/Video", "Example/Voice"],
                    runtime_estimated_at=ago(1390))
        writes, errors = [], []
        page.on("request", lambda r: writes.append(r.method) if r.method not in ("GET", "HEAD", "OPTIONS") else None)
        page.on("pageerror", lambda _: errors.append(True))
        page.route(origin + "/api/accounts", lambda r: r.fulfill(json=dict(accounts, mode="live", items=[])))
        page.route(origin + "/api/pool/nodes", lambda r: r.fulfill(json=dict(
            pool, mode="live", items=[node], total=1, stats=dict(pool["stats"], running_nodes=1, mode="live"))))
        page.route(re.compile(re.escape(origin) + r"/api/recipes/deployments(?:\?.*)?$"),
                   lambda r: r.fulfill(json=dict(items=[], total=0, running_count=0)))
        page.clock.install(time=now - timedelta(seconds=1))
        page.clock.pause_at(now)
        gpu = view == "gpu-pool"
        delayed = page.viewport_size["width"] == 390
        if delayed:
            # 首次查询只返回刚发现的云卡，模型和开卡时间会在异步观测完成后出现。
            evidence = {k: node.pop(k) for k in ("remote_observed_at", "remote_models", "runtime_estimated_at")}
        page.goto(origin + "/#/" + view)
        card = page.locator("article.gpu-node" if gpu else ".node-summary").filter(has_text="外部云卡")
        card.wait_for()
        if delayed:
            expect(card).to_contain_text("远端模型待核实")
            expect(card).to_contain_text("自动销卡时间待核实")
            node.update(evidence)
            with page.expect_response(lambda r: r.url == origin + "/api/pool/nodes" and r.ok, timeout=4500):
                page.clock.fast_forward(3100)
        expect(card).to_contain_text("Example/Video", timeout=2200)
        expect(card).to_contain_text("Example/Voice")
        expect(card).to_contain_text("只读")
        expect(card).to_contain_text("估算开卡")
        expect(card).to_contain_text("50 分")
        self.assertNotRegex(card.inner_text(), "空闲|导入|原面板快照")
        self.assertFalse(card.locator("button.gpu-model,.node-pin,.node-pick").count())
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth<=innerWidth+1"))
        if gpu:
            search = page.get_by_label("搜索显卡", exact=True)
            search.fill("voice")
            expect(card).to_be_visible()
            search.fill("no-results")
            expect(card).to_have_count(0)
        else:
            expect(page.locator(".services .metric-number")).to_contain_text("含远端 2 个")
            search = page.get_by_label("搜索模型名或承载显卡", exact=True)
            search.fill("voice")
            page.clock.fast_forward(250)
            expect(page.get_by_role("heading", name="远端模型 1 · 只读")).to_be_visible()
            search.fill("no-results")
            page.clock.fast_forward(250)
            expect(page.get_by_role("heading", name="远端模型 1 · 只读")).to_have_count(0)
        search.fill("")
        node.update(runtime_started_at=ago(1400), remote_models=["Example/Changed"])
        with page.expect_response(lambda r: r.url == origin + "/api/pool/nodes" and r.ok):
            page.clock.fast_forward(60_000)
        expect(card).to_contain_text("Example/Changed")
        # 搜索与短轮询也推进了虚拟时钟，按当前时刻核对剩余秒数。
        expiry = now + timedelta(minutes=40)
        remaining = (int(expiry.timestamp()) * 1000 - page.evaluate("Date.now()") + 500) // 1000
        minutes, seconds = divmod(remaining, 60)
        expect(card).to_contain_text(f"{minutes} 分" + (f" {seconds} 秒" if seconds else ""))
        expect(card).to_contain_text(expiry.astimezone().strftime("%m-%d %H:%M"))
        self.assertNotRegex(card.inner_text(), "Example/Video|估算开卡")
        node.update(runtime_started_at=None, runtime_estimated_at=ago(-12), remote_models=[])
        page.reload()
        expect(card).to_contain_text("自动销卡时间待核实")
        self.assertNotRegex(card.inner_text(), "Example/Changed|显卡空闲|已运行|距自动销卡还剩")
        node.update(status="stopped", remote_models=["Example/Stopped"])
        page.reload()
        expect(page.get_by_text("Example/Stopped", exact=False)).to_have_count(0)
        self.assertFalse(writes or errors)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
