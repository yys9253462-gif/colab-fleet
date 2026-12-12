"""隔离演练。检查部署列表按页大小缓存，账号迁移后只刷新有关数据。"""
import json
import re
import sys
import unittest
from urllib.parse import parse_qs, urlsplit

from playwright.sync_api import expect
from browser_simulation import login, simulation


class QueryScopeTest(unittest.TestCase):
    def test_dashboard_does_not_truncate_model_history(self):
        rows = [dict(id=f"dep-{i}", node_id="node-local", status="stopped", mode="simulation",
                     model_name=f"demo/model-{i}", node_name="演练节点", recipe_name="测试配方",
                     created_at="2026-01-01T00:00:00Z", elapsed_seconds=0) for i in range(80)]
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        page = ctx.new_page()
                        limits = []
                        target = re.compile(re.escape(origin + "/api/recipes/deployments") + r"(?:\?.*)?$")

                        def listing(route):
                            args = parse_qs(urlsplit(route.request.url).query)
                            size = int(args.get("limit", ["50"])[0])
                            limits.append(size)
                            route.fulfill(json={"items": rows[:size], "total": len(rows), "running_count": 0,
                                                "failed_count": 0, "stopped_count": len(rows)})

                        page.route(target, listing)
                        with page.expect_response(lambda r: target.fullmatch(r.url) and r.ok):
                            page.goto(origin + "/#/dashboard")
                        # 使用同一标签切页，保留总览已预热的缓存。
                        expect(page.get_by_text("算力总览", exact=True).first).to_be_attached()
                        page.goto(origin + "/#/deployments")
                        page.get_by_role("button", name=re.compile(r"已结束\s+80")).click()
                        pager = page.get_by_text(re.compile("条匹配记录"))
                        expect(pager).to_be_visible()
                        try:
                            expect(pager).to_contain_text("共 80 条匹配记录", timeout=3500)
                        finally:
                            print("模型列表", width, "请求上限", limits, "已显示", pager.inner_text(), flush=True)
                        page.get_by_placeholder(re.compile("搜索模型名")).fill("demo/model-79")
                        expect(page.get_by_text("demo/model-79", exact=True).first).to_be_visible()
                        self.assertEqual(limits.count(100), 1)
                    finally:
                        ctx.close()

    def test_ready_probes_refresh_each_list_only_once(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            ctx = login(browser, 1440, origin, password)
            try:
                page = ctx.new_page()
                base = origin + "/api/recipes/deployments"
                target = re.compile(re.escape(base) + r"(?:\?.*)?$")
                rows = [dict(id=f"dep-{i}", node_id=f"node-{i}", status="starting", mode="simulation",
                             model_name=f"demo/model-{i}", node_name="演练节点", recipe_name="测试配方",
                             created_at="2026-01-01T00:00:00Z") for i in range(6)]
                refresh = []
                pending = []

                def listing(route):
                    started = bool(pending)
                    if started:
                        refresh.append(parse_qs(urlsplit(route.request.url).query).get("limit", ["50"])[0])
                    items = [dict(row, status="running" if started else "starting") for row in rows]
                    route.fulfill(json={"items": items, "total": len(rows), "running_count": len(rows)})

                page.route(target, listing)
                page.route("**/api/recipes/deployments/*/live-status", lambda r: pending.append(r))
                page.goto(origin + "/#/deployments")
                for _ in range(120):
                    if len(pending) == len(rows):
                        break
                    page.wait_for_timeout(50)
                self.assertEqual(len(pending), len(rows))
                # 起始时两个查询视图均已挂载。慢响应统一到齐后模拟同一轮全部探活成功。
                refresh.clear()
                for route in pending:
                    route.fulfill(json={"stage": "ready", "stage_label": "已就绪", "ready": True, "recent_logs": []})
                page.wait_for_timeout(600)
                print("批量就绪后列表刷新", refresh, flush=True)
                self.assertCountEqual(refresh, ["50", "100"])
            finally:
                ctx.close()

    def test_transfer_refreshes_only_affected_queries(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            ctx = login(browser, 1440, origin, password)
            try:
                page = ctx.new_page()
                page.goto(origin + "/#/settings?tab=backup")
                pane = page.locator("section").filter(has=page.get_by_role("heading", name="导入账号凭证"))
                bundle = {"format": "colab-fleet-accounts", "version": 1, "payload": {"accounts": [
                    dict(alias="合成账号", email="query-scope@example.invalid", role="compute",
                         status="active", tier="free", cu_balance=0, cu_total_granted=0, batches=[])]}}
                pane.locator("input[type=file]").set_input_files(
                    {"name": "sample.json", "mimeType": "application/json", "buffer": json.dumps(bundle).encode()})
                submit = pane.get_by_role("button", name="导入账号", exact=True)
                expect(submit).to_be_enabled()
                reads = []
                page.on("request", lambda r: reads.append(urlsplit(r.url).path)
                        if r.method == "GET" and r.url.startswith(origin + "/api/") else None)
                with page.expect_response(lambda r: r.url.endswith("/api/accounts/credentials/import") and r.ok):
                    submit.click()
                expect(pane.get_by_text("已导入", exact=True)).to_be_visible()
                expect(submit).to_be_enabled()
                print("迁移后 GET", len(reads), sorted(reads), flush=True)
                self.assertIn("/api/accounts", reads)
                self.assertIn("/api/settings/onboarding", reads)
                self.assertFalse(set(reads) & {"/api/pool/nodes", "/api/proxies/overview",
                                               "/api/recipes/deployments", "/api/system/updates"})
            finally:
                ctx.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
