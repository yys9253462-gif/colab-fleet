"""用两页真实卡片验证发现时间和开卡时间的区别；只提供只读的合成账号/云卡视图。"""
import re
import sys
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


class DiscoveredNodeAccountPointsTest(unittest.TestCase):
    def test_time_source_and_account_rate(self):
        self.run_cases(("先同步后发现", "先发现后同步", "发现时同步", "官方开卡时间", "已知零余额", "费率未核实"))

    def test_verified_runtime_updates_the_card_dates(self):
        self.run_cases(("时间回执晚到", "真实开卡晚于同步", "无效日期回退", "未来时间回退", "既有准确时间", "停止节点不显示"))

    def test_public_runtime_matches_first_seen(self):
        self.run_cases(("可信时间与建档矛盾", "无法解析建档仍用官方时间", "一分钟时差可用"))

    def run_cases(self, cases):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            self.assertEqual(urlsplit(origin).hostname, "127.0.0.1")
            self.assertEqual(api.get("/api/health").json()["mode"], "simulation")
            summary = api.get("/api/accounts", headers=headers).json()
            pool = api.get("/api/pool/nodes", headers=headers).json()
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for view in ("gpu-pool", "deployments"):
                        for case in cases:
                            with self.subTest(width=width, view=view, case=case):
                                page = context.new_page()
                                try:
                                    self.check(page, origin, summary, pool, view, case)
                                finally:
                                    page.close()
                finally:
                    context.close()
        self.assertFalse(Path(data).exists())

    def check(self, page, origin, summary, pool, view, case):
        now = datetime.now(timezone.utc).replace(microsecond=0)
        def ago(minutes):
            return (now - timedelta(minutes=minutes)).isoformat()

        balance = 0 if case == "已知零余额" else 100
        def account(key, amount):
            return dict(id=key, alias=key, cu_balance=amount, cu_balance_observed=amount, cu_balance_reported=True,
                        cu_balance_observed_at=ago(60), cli_managed=True, cli_web_oauth=False)
        owner = account("共享账号", balance)
        accounts = dict(summary, mode="live", items=[owner, account("独立账号", 100)])

        def node(id_, label, owner_, rate, minutes, source="colab"):
            return dict(id=id_, name=label, account_id=owner_, mode="live", source_type=source,
                        status="running", gpu_type="T4-16GB", created_at=ago(minutes), cu_per_hour=rate,
                        idle_seconds=0, vram_total_gb=16, vram_used_gb=2, gpu_util_percent=12,
                        gpu_temperature_c=35, keep_alive_count=0)

        found_ago = {"先发现后同步": 120, "发现时同步": 60}.get(case, 30)
        source_prefix = {"官方开卡时间": "node-adopt-", "既有准确时间": "node-race-"}.get(case, "node-orphan-")
        nodes = [node("node-race-main", "甲卡", "共享账号", 10, 180),
                 node(source_prefix + "recovered", "收录卡", "共享账号", 0 if case == "费率未核实" else 10, found_ago),
                 node("node-race-independent", "其他卡", "独立账号", 2, 180),
                 node("local-fixture", "自有卡", "共享账号", 999, 300, "ssh")]
        if case == "真实开卡晚于同步":
            nodes[1]["runtime_started_at"] = ago(45)
        elif case == "无效日期回退":
            nodes[1]["runtime_started_at"] = "2025-02-30T12:00:00Z"
        elif case == "未来时间回退":
            nodes[1]["runtime_started_at"] = ago(-5)
        elif case == "既有准确时间":
            nodes[1]["runtime_started_at"] = None
        elif case == "停止节点不显示":
            nodes[1].update(status="stopped", runtime_started_at=ago(180))
        elif case == "可信时间与建档矛盾":
            nodes[1]["runtime_started_at"] = ago(27)
        elif case == "无法解析建档仍用官方时间":
            nodes[1].update(created_at="", runtime_started_at=ago(45))
        elif case == "一分钟时差可用":
            nodes[1]["runtime_started_at"] = ago(29)
        items = [dict(id="deployment-" + n["id"], model_name=n["name"] + "模型", node_id=n["id"],
                      node_name=n["name"], mode="live", status="running", recipe_name="演练配方",
                      created_at=ago(20), ready_at=ago(19), elapsed_seconds=60) for n in nodes]
        pool_view = dict(pool, total=len(nodes), items=nodes, stats=dict(pool["stats"], mode="live"))
        errors, writes = [], []
        page.on("pageerror", lambda _: errors.append(True))
        page.on("request", lambda r: writes.append(True) if r.method not in ("GET", "HEAD", "OPTIONS") else None)
        page.route(origin + "/api/accounts", lambda r: r.fulfill(json=accounts))
        page.route(origin + "/api/pool/nodes", lambda r: r.fulfill(json=pool_view))
        page.route(re.compile(re.escape(origin) + r"/api/recipes/deployments(?:\?.*)?$"),
                   lambda r: r.fulfill(json=dict(total=len(items), running_count=len(items), items=items)))
        page.route("**/api/recipes/deployments/*/live-status", lambda r: r.fulfill(json=dict(
            mode="live", ready=True, stage="ready", stage_label="演练就绪", latency_ms=12, recent_logs=[])))
        page.clock.install(time=now - timedelta(seconds=2))
        page.clock.pause_at(now)
        page.goto(origin + "/#/" + view)

        def card(n):
            if view == "gpu-pool":
                return page.locator(".nexus-card-hover").filter(has=page.get_by_text(n, exact=True))
            return page.locator("article").filter(has=page.get_by_role("heading", name=n + "模型", exact=True))

        def value(n, heading):
            return card(n).get_by_text(heading, exact=True).locator("..").locator("dd")

        def values(n):
            return tuple(value(n, label).inner_text() for label in ("剩余计算点", "预计可用计算点", "账号预计可用时长"))

        if case in ("时间回执晚到", "真实开卡晚于同步", "无效日期回退", "未来时间回退", "既有准确时间", "停止节点不显示",
                    "可信时间与建档矛盾", "无法解析建档仍用官方时间", "一分钟时差可用"):
            host_card = card("收录卡")
            expiry = host_card.locator('span[title*="开卡满 24 小时"]')
            host_card.wait_for()
            official_time = ago(30)
            minutes_elapsed = 30
            if case == "停止节点不显示":
                self.assertFalse(expiry.is_visible())
                self.assertFalse(host_card.get_by_text(re.compile(r"^(承载显卡)?(开卡|纳管)\s+\d")).count())
                self.assertFalse(card("自有卡").locator('span[title*="开卡满 24 小时"]').count())
                self.assertFalse(errors or writes)
                return
            if case == "时间回执晚到":
                self.assertFalse(expiry.count())
                expect(host_card).to_contain_text("自动销卡时间待核实")
                official_time = ago(150)
                # 正常轮询补回可信开卡时间，建档时间与节点编号均未变动。
                nodes[1]["runtime_started_at"] = official_time
                with page.expect_response(lambda r: r.url == origin + "/api/pool/nodes" and r.ok):
                    page.clock.fast_forward(60_000)
                minutes_elapsed = 151
            elif case in ("真实开卡晚于同步", "无法解析建档仍用官方时间"):
                official_time = ago(45)
                minutes_elapsed = 45
            elif case == "一分钟时差可用":
                official_time = ago(29)
                minutes_elapsed = 29
            exact = case in ("时间回执晚到", "真实开卡晚于同步", "既有准确时间", "无法解析建档仍用官方时间", "一分钟时差可用")
            stamp = datetime.fromisoformat(official_time).astimezone()
            end = stamp + timedelta(hours=24)
            # 先独立观察销卡日期，防止单靠账号余额的新提示掩盖读错了卡的时间字段。
            if exact:
                expect(expiry).to_contain_text(end.strftime("%m-%d %H:%M"), timeout=1800)
                hours, mins = divmod(1440 - minutes_elapsed, 60)
                self.assertIn(f"{hours} 时 {mins} 分", expiry.inner_text())
            else:
                self.assertFalse(expiry.count())
                expect(host_card).to_contain_text("自动销卡时间待核实")
            start_label = ("承载显卡" if view == "deployments" else "") + ("开卡" if exact else "纳管")
            expect(host_card.get_by_text(re.compile(r"^" + start_label + r"\s*" + stamp.strftime("%m-%d %H:%M") + "$")).last).to_be_visible()
            if view == "gpu-pool":
                dur_h, dur_m = divmod(minutes_elapsed, 60)
                duration = f"{dur_h} 时 {dur_m} 分" if dur_h else f"{dur_m} 分"
                prefix = "已运行" if exact else "已纳管"
                expect(host_card.get_by_text(re.compile("^" + prefix + r"\s*" + duration)).last).to_be_visible()
            expected = {"时间回执晚到": ("79.67 计算单元", "3 小时 59 分钟"), "真实开卡晚于同步": ("82.50 计算单元", "4 小时 7 分钟"),
                        "无法解析建档仍用官方时间": ("82.50 计算单元", "4 小时 7 分钟"), "一分钟时差可用": ("85.17 计算单元", "4 小时 15 分钟"),
                        "既有准确时间": ("85.00 计算单元", "4 小时 15 分钟")}.get(case, ("待同步", "待同步"))
            for label in ("甲卡", "收录卡"):
                self.assertEqual(values(label), ("100.00 计算单元", *expected))
            self.assertFalse(errors or writes)
            self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
            return

        expected, runway = {"先同步后发现": ("待同步", "待同步"), "先发现后同步": ("80.00 计算单元", "4 小时"),
                            "发现时同步": ("80.00 计算单元", "4 小时"), "官方开卡时间": ("85.00 计算单元", "4 小时 15 分钟"),
                            "已知零余额": ("0.00 计算单元", "0 分钟"), "费率未核实": ("待核对费率", "待核对费率")}[case]
        for label in ("甲卡", "收录卡"):
            self.assertEqual(values(label), (f"{balance:.2f} 计算单元", expected, runway),
                             "同一账号的估算必须依据可核实的开卡时间和全账号费率")
        self.assertEqual(values("其他卡"), ("100.00 计算单元", "98.00 计算单元", "2 天 1 小时"))
        self.assertFalse(card("自有卡").get_by_text("账号预计可用时长", exact=True).count())
        self.assertFalse(card("自有卡").get_by_text("距自动销卡还剩", exact=False).count())
        gpu_expiry = card("收录卡").locator('span[title*="开卡满 24 小时"]')
        if case == "官方开卡时间":
            self.assertTrue(gpu_expiry.is_visible())
            self.assertNotIn("账号预计可用时长", gpu_expiry.inner_text())
        else:
            self.assertFalse(gpu_expiry.count())
            expect(card("收录卡")).to_contain_text("自动销卡时间待核实")
        details = card("收录卡").locator("details").filter(has_text="共享账号")
        details.locator("summary").click()
        note = details.locator("p").inner_text()
        if case == "费率未核实":
            self.assertNotIn("账号当前合计费率", note)
        else:
            self.assertIn("20.00 计算单元/时", note)
        if case == "先同步后发现":
            self.assertRegex(note, "同步.{0,12}余额|余额.{0,12}同步")
            self.assertRegex(note, "发现|纳管")
            # 只更新下一次只读轮询的合成余额快照，页面自行恢复。
            owner["cu_balance_observed_at"] = ago(14)
            with page.expect_response(lambda r: r.url == origin + "/api/accounts" and r.ok):
                page.clock.fast_forward(60_000)
            for label in ("甲卡", "收录卡"):
                expect(value(label, "预计可用计算点")).to_have_text("95.00 计算单元")
                expect(value(label, "账号预计可用时长")).to_have_text("4 小时 45 分钟")
        self.assertFalse(errors or writes)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
