"""显卡池计算点和账号预计可用时长的浏览器回归。可在程序路径后传入截图目录。"""

import sys
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


class PoolAccountPointsTest(unittest.TestCase):
    def test_account_points_on_desktop_and_mobile(self):
        now = datetime.now(timezone.utc).replace(microsecond=0)

        def iso(hours_ago):
            return (now - timedelta(hours=hours_ago)).isoformat()

        def account(name, observed, balance, reported=True):
            item = dict(id=name, alias=name, cu_balance=balance, cu_balance_reported=reported,
                        cli_managed=True, cli_web_oauth=False)
            if observed is not None:
                item.update(cu_balance_observed=observed, cu_balance_observed_at=iso(2))
            return item

        def node(name, owner, rate, age, status="running", source="colab"):
            return dict(id="node-race-" + name, name=name, account_id=owner, mode="live",
                        source_type=source, status=status, gpu_type="T4-16GB", created_at=iso(age),
                        cu_per_hour=rate, idle_seconds=0, vram_total_gb=16, vram_used_gb=2,
                        gpu_util_percent=12, gpu_temperature_c=35, keep_alive_count=0)

        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            accounts = api.get("/api/accounts", headers=headers).json()
            accounts.update(mode="live", items=[
                account("A5", 120, 100), account("A2", 0, 0),
                account("待同步号", None, 50, False), account("费率待核", 20, 20),
                dict(account("过期批次", 80, 30), batches=[dict(expires_at=iso(1))]),
                account("长续航号", 520, 520), account("无在线卡", 60, 60),
                account("小额号", 0.05, 0.05),
            ])
            pool = api.get("/api/pool/nodes", headers=headers).json()
            pool["stats"]["mode"] = "live"
            pool["items"] = [
                node("云卡一", "A5", 10, 4), node("云卡二", "A5", 5, 1, "orphan"),
                node("零额卡", "A2", 1.32, 3), node("已停止云卡", "A5", 999, 5, "stopped"),
                node("别名重复也不串账", "missing", 12, 2), node("未同步云卡", "待同步号", 3, 1),
                node("无费率云卡", "费率待核", 0, 1), node("自有测试主机", "A5", 999, 3, source="ssh"),
                node("跨过期批次", "过期批次", 12, 3),
                dict(node("旧模式云卡", "A5", 999, 3), mode="simulation"),
                node("长续航卡", "长续航号", 10, 23), node("离线卡", "无在线卡", 9, 1, "stopped"),
                node("即将耗尽卡", "小额号", 6, 0),
            ]
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.clock.install(time=now - timedelta(seconds=2))
                        page.clock.pause_at(now)
                        errors, details = [], []
                        page.on("pageerror", lambda e: errors.append(str(e)))
                        page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)
                        page.on("request", lambda r: details.append(r.url) if "/api/accounts/" in r.url else None)
                        page.route(origin + "/api/accounts", lambda r: r.fulfill(json=accounts))
                        page.route(origin + "/api/pool/nodes", lambda r: r.fulfill(json=pool))
                        page.goto(origin + "/#/gpu-pool")

                        def card(name):
                            return page.locator(".nexus-card-hover").filter(has=page.get_by_text(name, exact=True))

                        def value(name, term):
                            return card(name).get_by_text(term, exact=True).locator("..").locator("dd")

                        runway = "账号预计可用时长"
                        for name in ("云卡一", "云卡二", "已停止云卡"):
                            expect(value(name, "剩余计算点")).to_have_text("120.00 计算单元")
                            expect(value(name, "预计可用计算点")).to_have_text("75.00 计算单元")
                            expect(value(name, runway)).to_have_text("5 小时")
                        expect(value("长续航卡", runway)).to_have_text("2 天 2 小时")
                        expiry = card("长续航卡").locator('[title^="开卡满 24 小时"]')
                        expect(expiry).to_contain_text("距自动销卡还剩")
                        expect(expiry).to_contain_text("1 时")
                        expect(expiry).not_to_contain_text(runway)
                        expect(value("离线卡", runway)).to_have_text("暂无消耗")
                        expect(value("即将耗尽卡", runway)).to_have_text("不足 1 分钟")
                        expect(value("零额卡", "剩余计算点")).to_have_text("0.00 计算单元")
                        expect(value("零额卡", "预计可用计算点")).to_have_text("0.00 计算单元")
                        expect(value("零额卡", runway)).to_have_text("0 分钟")
                        expect(value("未同步云卡", "剩余计算点")).to_have_text("待同步")
                        expect(value("未同步云卡", runway)).to_have_text("待同步")
                        expect(value("别名重复也不串账", "预计可用计算点")).to_have_text("—")
                        expect(value("别名重复也不串账", runway)).to_have_text("—")
                        expect(value("无费率云卡", "预计可用计算点")).to_have_text("待核对费率")
                        expect(value("无费率云卡", runway)).to_have_text("待核对费率")
                        expect(value("跨过期批次", "预计可用计算点")).to_have_text("待同步")
                        expect(value("跨过期批次", runway)).to_have_text("待同步")
                        expect(value("旧模式云卡", "剩余计算点")).to_have_text("待同步")
                        expect(card("自有测试主机").get_by_text("剩余计算点", exact=True)).to_have_count(0)
                        expect(card("自有测试主机").get_by_text(runway, exact=True)).to_have_count(0)
                        expect(page.get_by_text("账号余额已耗尽", exact=True)).to_have_count(0)
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                        if SCREENSHOTS:
                            SCREENSHOTS.mkdir(parents=True, exist_ok=True)
                            card("云卡一").scroll_into_view_if_needed()
                            card("云卡一").screenshot(path=str(SCREENSHOTS / f"显卡池账号计算点-{width}.png"))
                        card("云卡一").locator("summary").click()
                        expect(card("云卡一")).to_contain_text("15.00 计算单元/时")
                        page.get_by_role("button", name="运行中", exact=True).click()
                        expect(card("云卡二")).to_have_count(0)
                        expect(value("云卡一", runway)).to_have_text("5 小时")
                        page.get_by_role("button", name="全部状态", exact=True).click()
                        page.clock.fast_forward(120_000)
                        expect(value("云卡一", "预计可用计算点")).to_have_text("74.50 计算单元")
                        expect(value("云卡一", runway)).to_have_text("4 小时 58 分钟")
                        expect(value("云卡二", "剩余计算点")).to_have_text("120.00 计算单元")
                        self.assertEqual(details, [])
                        self.assertEqual(errors, [])
                    finally:
                        context.close()


if __name__ == "__main__":
    BINARY = sys.argv[1]
    SCREENSHOTS = Path(sys.argv[2]) if len(sys.argv) > 2 else None
    unittest.main(argv=sys.argv[:1])
