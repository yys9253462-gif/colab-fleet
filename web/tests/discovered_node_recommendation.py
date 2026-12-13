"""验证另一个控制台纳管的显卡不会被当成空闲卡优先推荐。"""
import re
import sys
import unittest
from datetime import datetime, timezone
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation
from recipe_deploy_target import open_kokoro


REMOTE = "node-colab-imported"
IDLE = "node-race-here"


class DiscoveredRecommendationTest(unittest.TestCase):
    def test_unknown_nodes(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            self.assertEqual(urlsplit(origin).hostname, "127.0.0.1")
            self.assertEqual(api.get("/api/health").json()["mode"], "simulation")
            pool = api.get("/api/pool/nodes", headers=headers).json()
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for view in ("在线显卡", "优先空闲卡", "只有纳管卡"):
                        with self.subTest(width=width, view=view):
                            page = context.new_page()
                            try:
                                self.check(page, origin, pool, view)
                            finally:
                                page.close()
                finally:
                    context.close()
        self.assertFalse(Path(data).exists())

    def check(self, page, origin, pool, view):
        now = datetime.now(timezone.utc).isoformat()
        def node(key, label, size):
            return dict(id=key, name=label, account_id="fixture", source_type="colab", mode="live",
                        gpu_type="G4" if size == 96 else "L4", status="running", created_at=now,
                        vram_total_gb=size, vram_used_gb=0, disk_total_gb=195, disk_used_gb=0)

        nodes = [node(REMOTE, "外部云卡", 96)]
        if view != "只有纳管卡":
            nodes.append(node(IDLE, "本地空闲卡", 24))
        capacities = [dict(node_id=n["id"], total_vram_gb=n["vram_total_gb"],
                           occupied_vram_gb=0, active_deployments=0) for n in nodes]
        errors, submissions = [], []
        page.set_default_timeout(5000)
        page.on("pageerror", lambda _: errors.append(True))
        page.on("request", lambda r: submissions.append(True) if r.url.endswith("/api/recipes/deploy") else None)
        page.route(origin + "/api/recipes/deploy", lambda r: r.abort())
        page.route(origin + "/api/pool/nodes", lambda r: r.fulfill(json=dict(
            pool, total=len(nodes), items=nodes, stats=dict(pool["stats"], mode="live"))))
        page.route(re.compile(re.escape(origin) + r"/api/recipes/deployments(?:\?.*)?$"),
                   lambda r: r.fulfill(json=dict(total=0, running_count=0, items=[])))
        page.route(origin + "/api/recipes/vram-matrix", lambda r: r.fulfill(json=dict(
            required_vram_gb=2, node_capacities=capacities)))
        if view == "在线显卡":
            page.goto(origin + "/#/deployments")
            card = page.locator(".node-summary").filter(has_text="外部云卡")
            card.wait_for()
            self.assertNotIn("空闲", card.inner_text())
            expect(card).to_contain_text("原面板快照")
            expect(card.locator(".node-pin, .node-pick")).to_have_count(0)
            expect(page.locator(".node-count")).to_contain_text("空闲 1 张")
            expect(page.locator(".node-header [role=status]")).to_have_count(0)
            expect(page.locator(".node-pick")).to_have_count(1)
        else:
            page.goto(origin + "/#/recipes")
            guide = page.get_by_label("选择参考在线显卡")
            option = guide.locator(f'option[value="{REMOTE}"]')
            option.wait_for(state="attached")
            guide_text = option.inner_text()
            automatic = guide.locator('option[value=""]').inner_text()
            open_kokoro(page)
            dialog = page.get_by_role("dialog")
            target = dialog.get_by_label(re.compile("目标算力节点|目标显卡"))
            target.wait_for()
            expected = IDLE if view == "优先空闲卡" else ""
            expect(target).to_have_value(expected)
            self.assertNotIn("[空闲]", guide_text)
            if expected:
                self.assertIn("本地空闲卡", automatic)
            else:
                expect(dialog.get_by_role("button", name="请选择目标显卡")).to_be_disabled()
            target.select_option(REMOTE)
            expect(target).to_have_value(REMOTE)
            expect(target.locator("option:checked")).not_to_contain_text("[空闲]")
            expect(dialog).to_contain_text("请先核实")
            expect(dialog.get_by_role("button", name="确认一键部署")).to_be_enabled()
        self.assertFalse(errors or submissions)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
