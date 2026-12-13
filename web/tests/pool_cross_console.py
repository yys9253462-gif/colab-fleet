"""两份演练视图模拟同一张云卡在不同控制台的记录，禁止对节点发起操作。"""
import json
import re
import sys
import unittest
from datetime import datetime, timedelta, timezone
from playwright.sync_api import expect
from browser_simulation import login, simulation


class CrossConsole(unittest.TestCase):
    def test_discovery_is_not_idle_or_a_fresh_lease(self):
        self.exercise(False)

    def test_read_only_transfer_matches_single_instance(self):
        self.exercise(True)

    def exercise(self, transfer):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            pool = api.get("/api/pool/nodes", headers=headers).json()
            accounts = api.get("/api/accounts", headers=headers).json()
            pool["stats"].update(mode="live", running_nodes=1, total_vram_gb=96, used_vram_gb=0)
            for width in (1440, 390):
                ctx = login(browser, width, origin, password)
                try:
                    self.check(ctx.new_page(), origin, pool, accounts, transfer)
                finally:
                    ctx.close()

    def check(self, page, origin, pool, accounts, transfer):
        now = datetime.now(timezone.utc).replace(microsecond=0)
        start = now - timedelta(hours=23, minutes=10)
        ep = "unit-test-cloud-instance"
        n = dict(id="node-colab-new", name="异地云卡", account_id="new", mode="live", source_type="colab",
                 status="running", gpu_type="G4", created_at=(now-timedelta(seconds=8)).isoformat(),
                 colab_endpoint=ep, cu_per_hour=12.35, idle_seconds=0, vram_total_gb=96,
                 vram_used_gb=0, gpu_util_percent=0, keep_alive_count=0)
        original = dict(n, id="node-race-original", account_id="old", created_at=start.isoformat(),
                        name="原始云卡", vram_used_gb=74, gpu_temperature_c=31)
        active = n
        items = []
        writes, errors = [], []
        page.on("pageerror", lambda _: errors.append(True))
        page.on("request", lambda r: writes.append(r.method) if r.method not in ("GET", "HEAD", "OPTIONS") else None)
        page.route(origin + "/api/accounts", lambda r: r.fulfill(json=dict(accounts, mode="live", items=[])))
        page.route(origin + "/api/pool/nodes", lambda r: r.fulfill(json=dict(pool, total=1, items=[active])))
        page.route(re.compile(re.escape(origin) + r"/api/recipes/deployments(?:\?.*)?$"),
                   lambda r: r.fulfill(json=dict(total=len(items), running_count=len(items), items=items)))
        page.clock.install(time=now-timedelta(seconds=1))
        page.clock.pause_at(now)
        page.goto(origin + "/#/gpu-pool")
        card = page.locator("article.gpu-node")
        expect(card).to_contain_text("异地云卡")
        if not transfer:
            self.assertNotIn("显卡空闲", card.inner_text())
            self.assertNotIn("距自动销卡还剩", card.inner_text())
            expect(card).to_contain_text("已纳管")
            expect(card).to_contain_text("自动销卡时间待核实")
            expect(card).to_contain_text("远端模型待核实")
            expect(card.get_by_label("显存占用率暂无读数")).to_be_visible()
            self.assertNotIn("已占用 0.0 GB", page.locator(".pool-overview").inner_text())
        else:
            active = original
            items.append(dict(id="unit-model", node_id=original["id"], status="running", mode="live",
                              model_name="Example/Video", recipe_name="测试配方", created_at=start.isoformat()))
            page.reload()
            expect(card).to_contain_text("Example/Video")
            with page.expect_download(timeout=3500) as download:
                card.get_by_role("button", name="导出显卡快照").click(timeout=2500)
            raw = download.value.path().read_bytes()
            self.assertNotIn(ep.encode(), raw)
            self.assertNotIn(b"node-race-original", raw)
            payload = json.loads(raw)
            self.assertEqual(set(payload), {"version", "fingerprint", "models", "startedAt", "capturedAt"})
            items.clear()
            active = n
            page.reload()
            upload = card.locator('input[type="file"]')

            def send(obj):
                upload.set_input_files(dict(name="显卡.json", mimeType="application/json",
                                            buffer=json.dumps(obj).encode()))

            send(dict(payload, fingerprint="1"*64))
            expect(page.get_by_text(re.compile("不属于这张显卡"))).to_be_visible()
            self.assertNotIn("Example/Video", card.inner_text())
            send(dict(payload, startedAt=int((now+timedelta(minutes=10)).timestamp()*1000)))
            expect(page.get_by_text(re.compile("快照时间无效"))).to_be_visible()
            send(dict(payload, models=["expired"], startedAt=int((now-timedelta(days=2)).timestamp()*1000)))
            self.assertNotIn("expired", card.inner_text())
            send(payload)
            expect(card).to_contain_text("原面板快照")
            expect(card).to_contain_text("Example/Video")
            expect(card).to_contain_text("50 分")
            expect(card).to_contain_text((start+timedelta(hours=24)).astimezone().strftime("%m-%d %H:%M"))
            self.assertNotIn("已运行 8 秒", card.inner_text())
            self.assertFalse(card.locator("button.gpu-model").count())
            n["colab_endpoint"] = "another-instance"
            page.reload()
            expect(card).to_contain_text("远端模型待核实")
            self.assertNotIn("Example/Video", card.inner_text())
            n["colab_endpoint"] = ep
            page.reload()
            expect(card).to_contain_text("Example/Video")
            search = page.get_by_placeholder("搜索显卡、地区或模型")
            search.fill("Example/Video")
            expect(card).to_be_visible()
            search.fill("")
            page.goto(origin + "/#/deployments")
            expect(page.get_by_text("Example/Video", exact=False).first).to_be_visible()
            page.goto(origin + "/#/gpu-pool")
            n["runtime_started_at"] = (start-timedelta(minutes=10)).isoformat()
            page.reload()
            expect(card).to_contain_text("40 分")
            card.get_by_role("button", name="移除快照").click()
            expect(card).to_contain_text("远端模型待核实")
            expect(card).to_contain_text("40 分")
        self.assertFalse(writes or errors)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
