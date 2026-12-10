"""运行余额显示回归：python web/tests/account_balance_display.py <已内嵌前端的程序>。"""

import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


class BalanceDisplayTest(unittest.TestCase):
    def test_balance_after_freeze(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            accounts = {}
            for alias, role, amount in (("算力账号", "compute", 12), ("存储账号", "storage", 4.5),
                                        ("冻结演练", "compute", 73.5), ("零额账号", "compute", 0)):
                response = api.post("/api/accounts", headers=headers, data={
                    "alias": alias, "email": f"account{len(accounts)}@example.com",
                    "role": role, "cu_balance": amount,
                })
                self.assertTrue(response.ok, "演练建档失败")
                accounts[alias] = response.json()["id"]

            def change(alias, status):
                response = api.patch("/api/accounts/" + accounts[alias], headers=headers,
                                     data={"status": status})
                self.assertTrue(response.ok, "更新演练账号状态失败")

            def confirm_totals(total, usable):
                summary = api.get("/api/accounts", headers=headers).json()
                ledger = api.get("/api/ledger/summary?days=30", headers=headers).json()
                self.assertEqual(summary["total_cu_balance"], total)
                self.assertEqual(ledger["total_cu_remaining"], total)
                self.assertEqual(summary["usable_cu_balance"], usable)
                return summary

            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    page = context.new_page()
                    errors = []
                    page.on("pageerror", lambda _: errors.append("页面异常"))
                    page.on("console", lambda m: errors.append("控制台错误") if m.type == "error" else None)

                    def open_page(route):
                        page.goto("about:blank")
                        with page.expect_response(lambda r: r.url == origin + "/api/accounts" and r.ok):
                            page.goto(origin + "/#/" + route)

                    def metric(label):
                        return page.locator(".nexus-card-hover").filter(has=page.get_by_text(label, exact=True))

                    def check_views(stage, amount, usable=None, unavailable=None):
                        values = {}
                        open_page("accounts")
                        account_card = metric("账号总余额")
                        field = account_card.locator("span.tabular-nums")
                        expect(field).to_be_visible()
                        values["账号"] = field.inner_text()
                        top = page.locator('button[title$="（点击查看账号）"]')
                        expect(top).to_have_count(1)
                        if width == 390:
                            expect(top).to_be_hidden()
                        else:
                            expect(top).to_be_visible()
                        values["顶栏"] = top.text_content().strip()
                        if usable is not None:
                            expect(metric("托管算力账号")).to_contain_text("可调度余额 " + usable + " 计算单元")
                        open_page("dashboard")
                        overview = metric("全池剩余计算单元")
                        field = overview.locator("span.tabular-nums")
                        expect(field).to_be_visible()
                        values["总览"] = field.inner_text()
                        if usable is not None:
                            expect(overview).to_contain_text("可调度 " + usable + " 计算单元")
                        for area, actual in values.items():
                            expected = ({"账号": unavailable, "顶栏": unavailable, "总览": "待核对"}[area]
                                        if unavailable else amount)
                            with self.subTest(width=width, stage=stage, area=area):
                                self.assertEqual(actual, expected)
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))

                    for alias in ("算力账号", "存储账号", "冻结演练"):
                        change(alias, "active")
                    confirm_totals(90, 85.5)
                    check_views("冻结前", "90.0", "85.5")
                    open_page("accounts")
                    fixture = metric("冻结演练")
                    fixture.get_by_role("button", name="编辑", exact=True).click()
                    dialog = page.get_by_role("dialog")
                    dialog.locator("select").filter(has=page.locator("option[value=frozen]")).select_option("frozen")
                    with page.expect_response(lambda r: r.request.method == "PATCH" and r.ok):
                        dialog.get_by_role("button", name="保存账号", exact=True).click()
                    expect(dialog).to_have_count(0)
                    expect(fixture).to_contain_text("73.5 计算单元")
                    summary = confirm_totals(16.5, 12)
                    check_views("冻结后", "16.5", "12.0")

                    # 两个演练账号的余额仍为正，但暂停后只有零余额账号进入合计。
                    change("算力账号", "paused")
                    change("存储账号", "paused")
                    confirm_totals(0, 0)
                    check_views("公开零余额", "0.0", "0.0")

                    # 本地演练 API 的新账号均公开余额。仅在浏览器中替换读取回执，模拟云端未公开。
                    for item in summary["items"]:
                        if item["alias"] == "冻结演练":
                            item["cu_balance_reported"] = False
                    page.route(origin + "/api/accounts", lambda route: route.fulfill(json=summary))
                    check_views("部分公开", "16.5")
                    for item in summary["items"]:
                        item["cu_balance_reported"] = False
                    summary.update(total_cu_balance=0, usable_cu_balance=0)
                    check_views("全部未公开", None, unavailable="未公开")
                    for item in summary["items"]:
                        item.update(cli_managed=True, cli_web_oauth=False)
                    check_views("原生命令行尚待同步", None, unavailable="待核实")
                    summary.update(items=[], total=0)
                    check_views("无账号", "0.0")
                    self.assertEqual(errors, [])
                finally:
                    context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
