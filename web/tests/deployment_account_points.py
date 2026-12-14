"""用实际模型页面验证账号计算点、续航和承载卡倒计时。"""
import re
import sys
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


class DeploymentAccountPointsTest(unittest.TestCase):
    def test_model_owner_and_independent_expiry(self):
        now = datetime.now(timezone.utc).replace(microsecond=0)

        def iso(hours_ago):
            return (now - timedelta(hours=hours_ago)).isoformat()

        def account(owner, observed, balance):
            item = dict(id=owner, alias=owner, cu_balance=balance, cu_balance_reported=observed is not None,
                        cli_managed=True, cli_web_oauth=False)
            if observed is not None:
                item.update(cu_balance_observed=observed, cu_balance_observed_at=iso(2))
            return item

        def node(name, owner, age, rate, status="running", source="colab"):
            return dict(id="node-race-" + name, name=name, account_id=owner, source_type=source,
                        status=status, gpu_type="T4-16GB", created_at=iso(age), mode="live",
                        cu_per_hour=rate, keep_alive_count=0, vram_total_gb=16, vram_used_gb=2)

        def model(name, host):
            return dict(id="dep-" + name, model_name=name, node_id="node-race-" + host, node_name=host,
                        status="running", mode="live", recipe_name="演练模型", created_at=iso(.25),
                        ready_at=iso(.2), elapsed_seconds=180)

        # 甲、乙、空闲卡都占用 A5 的计算点；甲上的重复模型不能重复计费。
        nodes = [node("first", "A5", 23, 10), node("second", "A5", 1, 5, "warm"),
                 node("idle", "A5", 3, 5), node("stopped", "A5", 4, 100, "stopped"),
                 node("zero", "A2", 18, 8), node("ssh", "A5", 8, 100, source="ssh"),
                 node("unknown", "未同步", 10, 1)]
        # 不同节点允许同名，部署关联须使用 node_id。
        nodes[4]["name"] = "first"
        models = [model("模型甲", "first"), model("同卡模型", "first"), model("模型乙", "second"),
                  model("零余额模型", "zero"), model("自有主机模型", "ssh"),
                  model("缺少节点模型", "gone"), model("尚未同步模型", "unknown")]
        models.extend(model(f"分页样本-{i}", "first") for i in range(6))
        models[3]["node_name"] = "first"
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            accounts = api.get("/api/accounts", headers=headers).json()
            accounts.update(mode="live", items=[account("A5", 1080, 1035), account("A2", 0, 0),
                                                account("未同步", None, 90)])
            pool = api.get("/api/pool/nodes", headers=headers).json()
            pool.update(total=len(nodes), items=nodes)
            pool["stats"]["mode"] = "live"
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.clock.install(time=now - timedelta(seconds=2))
                        page.clock.pause_at(now)
                        errors, account_requests = [], []
                        page.on("pageerror", lambda exc: errors.append(str(exc)))
                        page.on("request", lambda req: account_requests.append(req.url)
                                if req.url.startswith(origin + "/api/accounts") else None)
                        page.route(origin + "/api/accounts", lambda r: r.fulfill(json=accounts))
                        page.route(origin + "/api/pool/nodes", lambda r: r.fulfill(json=pool))
                        page.route(re.compile(re.escape(origin) + r"/api/recipes/deployments(?:\?.*)?$"),
                                   lambda r: r.fulfill(json=dict(total=len(models), items=models)))
                        page.route("**/api/recipes/deployments/*/live-status", lambda r: r.fulfill(json=dict(
                            mode="live", ready=True, stage="ready", stage_label="已就绪", latency_ms=183,
                            recent_logs=[])))
                        page.goto(origin + "/#/deployments")

                        def card(name):
                            return page.locator("article").filter(has=page.get_by_role("heading", name=name, exact=True))

                        def metric(name, field):
                            return card(name).get_by_text(field, exact=True).locator("..").locator("dd")

                        def check_shared(name, points="1,000.00 计算单元", runway="2 天 2 小时"):
                            expect(metric(name, "剩余计算点")).to_have_text("1,080.00 计算单元", timeout=2500)
                            expect(metric(name, "预计可用计算点")).to_have_text(points)
                            expect(metric(name, "账号预计可用时长")).to_have_text(runway)

                        for name in ("模型甲", "同卡模型", "模型乙"):
                            check_shared(name)
                        self.assertEqual(account_requests, [origin + "/api/accounts"])
                        for name, remaining in (("模型甲", "1 时"), ("同卡模型", "1 时"), ("模型乙", "23 时")):
                            expiry = card(name).get_by_text("距自动销卡还剩", exact=False).last
                            expect(expiry).to_contain_text(remaining)
                            expect(expiry).not_to_contain_text("账号预计可用时长")
                        expect(metric("零余额模型", "账号预计可用时长")).to_have_text("0 分钟")
                        expect(metric("尚未同步模型", "剩余计算点")).to_have_text("待同步")
                        expect(card("自有主机模型").get_by_text("账号预计可用时长", exact=True)).to_have_count(0)
                        expect(card("自有主机模型").get_by_text("距自动销卡还剩", exact=False)).to_have_count(0)
                        expect(card("缺少节点模型").get_by_text("暂无承载显卡信息", exact=False)).to_be_visible()
                        expect(card("缺少节点模型").get_by_text("距自动销卡还剩", exact=False)).to_have_count(0)
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                        if SCREENSHOTS:
                            SCREENSHOTS.mkdir(parents=True, exist_ok=True)
                            viewport = page.viewport_size
                            height = int(card("模型甲").bounding_box()["height"]) + 180
                            page.set_viewport_size(dict(width=width, height=max(height, viewport["height"])))
                            card("模型甲").evaluate("element => element.scrollIntoView({block: 'center'})")
                            card("模型甲").screenshot(path=str(SCREENSHOTS / f"模型账号时长-{width}.png"))
                            page.set_viewport_size(viewport)
                        page.get_by_role("button", name="下一页", exact=True).click()
                        check_shared("分页样本-5")
                        search = page.get_by_placeholder(re.compile("搜索模型名"))
                        search.fill("模型乙")
                        page.clock.fast_forward(200)
                        expect(page.locator("article")).to_have_count(1)
                        check_shared("模型乙")
                        page.clock.fast_forward(120_000)
                        check_shared("模型乙", "999.33 计算单元", "2 天 1 小时")
                        card("模型乙").get_by_role("button", name="实时日志", exact=True).click()
                        expect(card("模型乙").get_by_role("button", name="收起日志", exact=True)).to_be_visible()
                        self.assertTrue(all(url == origin + "/api/accounts" for url in account_requests))
                        self.assertEqual(errors, [])
                    finally:
                        context.close()


if __name__ == "__main__":
    BINARY = sys.argv[1]
    SCREENSHOTS = Path(sys.argv[2]) if len(sys.argv) > 2 else None
    unittest.main(argv=sys.argv[:1])
