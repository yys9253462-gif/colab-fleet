"""列表显示同一部署重新启动时，不应继续展示缓存的已就绪或让旧探针覆盖新状态。"""
import re
import sys
import unittest

from playwright.sync_api import expect
from browser_simulation import login, simulation


class DeploymentTransitionTest(unittest.TestCase):
    def test_refresh_after_external_restart(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                for late in (False, True):
                    with self.subTest(width=width, late=late):
                        ctx = login(browser, width, origin, password)
                        try:
                            self.check(ctx.new_page(), origin, late)
                        finally:
                            ctx.close()

    def check(self, page, origin, late):
        page.clock.install()
        errors, held, reads, probes = [], [], [], []
        page.on("pageerror", lambda e: errors.append(type(e).__name__))
        item = dict(id="reload-model", node_id="offline", status="running", mode="simulation",
                    model_name="演练重启", recipe_name="演练配方", node_name="演练节点",
                    tuning_protocol="openai-chat", created_at="2026-01-01T00:00:00Z",
                    ready_at="2026-01-01T00:00:30Z")
        base = origin + "/api/recipes/deployments"
        endpoint = base + "/reload-model/live-status"

        def listing(route):
            reads.append(item["status"])
            route.fulfill(json={"items": [item], "total": 1})

        def result(ready):
            return dict(deployment_id=item["id"], model_name=item["model_name"], ready=ready,
                        stage="ready" if ready else "loading", latency_ms=19 if ready else 0,
                        stage_label="已就绪" if ready else "正在加载显存", mode="simulation",
                        checked_at="2026-01-01T00:02:00Z", recent_logs=[])

        def check_probe(route):
            ready = item["status"] == "running"
            probes.append(ready)
            if late and ready and len(probes) == 2:
                held.append(route)
            else:
                route.fulfill(json=result(ready))

        page.route(re.compile(re.escape(base) + r"(?:\?.*)?$"), listing)
        page.route(endpoint, check_probe)
        page.goto(origin + "/#/deployments")
        card = page.locator("article").filter(has_text="演练重启")
        expect(card).to_contain_text("已就绪 · 19ms")
        if late:
            with page.expect_request(lambda r: r.url == endpoint):
                card.get_by_role("button", name="刷新负载", exact=True).click()
            self.assertEqual(len(held), 1)

        item["status"] = "starting"
        with page.expect_response(lambda r: r.url.split("?")[0] == base):
            page.get_by_role("button", name="刷新", exact=True).click()
        page.evaluate("() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))")
        if held:
            held[0].fulfill(json=result(True))
        self.assertEqual(reads[-1], "starting")
        page.clock.fast_forward(9000)
        expect(card).not_to_contain_text("已就绪 · 19ms", timeout=1700)
        self.assertIn(False, probes, "外部重启后探活轮询没有恢复")
        self.assertEqual(errors, [])
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
