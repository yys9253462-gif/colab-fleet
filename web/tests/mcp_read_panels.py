"""先用本地 mcp_read 查询未校准的演练账本，再与管理面板核对。"""

import sqlite3
import sys
import unittest
from contextlib import closing
from datetime import datetime, timedelta, timezone
from pathlib import Path

from browser_simulation import login, simulation


ACCOUNTS = [
    ("lead", "高额批次", 1),
    ("tie-a", "过期混合", 999),
    ("tie-b", "同额批次", 4.25),
    ("tiny", "微额批次", 0.001),
    ("zero", "已知零额", 0),
    ("unknown", "未报额度", 75),
]


def seed(data):
    day = datetime.now(timezone.utc).replace(hour=0, minute=0, second=0, microsecond=0)

    def stamp(days, legacy=False, last=False):
        at = day + timedelta(days=days, hours=23 if last else 0, minutes=59 if last else 0, seconds=59 if last else 0)
        return at.strftime("%Y-%m-%d %H:%M:%S" if legacy else "%Y-%m-%dT%H:%M:%SZ")

    path = Path(data, "nexus_v2.db")
    with closing(sqlite3.connect(path)) as db, db:
        db.executemany("""INSERT INTO accounts(id,alias,email,cu_balance,created_at,updated_at)
                          VALUES(?,?,?,?,?,?)""", [(i, name, f"{i}@example.invalid", balance, stamp(-8), stamp(-1))
                                                   for i, name, balance in ACCOUNTS])
        db.execute("""INSERT INTO google_account_bindings(account_id,mode,email_key)
                      VALUES('unknown','live','unknown@example.invalid')""")
        for key, owner, amount, expiry in [
                ("lead-batch", "lead", 12.4321, 10), ("kept", "tie-a", 4.25, 7),
                ("expired", "tie-a", 994.75, -1), ("tiny-batch", "tiny", 0.001, 7)]:
            db.execute("""INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,note)
                          VALUES(?,?,?,?,?,?,?)""", (key, owner, amount, amount, stamp(-8), stamp(expiry), key))
        db.executemany("""INSERT INTO ledger_records(id,account_id,account_alias,gpu_type,cu_consumed,
                          balance_adjustment_cu,mode,created_at) VALUES(?,'lead','高额批次','T4',?,?,?,?)""", [
            ("window-start", 1, 0, "simulation", stamp(-6)),
            ("window-start-old", 2, 0, "simulation", stamp(-6, legacy=True)),
            ("today", 4, 0, "simulation", stamp(0)), ("today-old", 8, 0, "simulation", stamp(0, legacy=True)),
            ("before", 16, 0, "simulation", stamp(-7, last=True)),
            ("tomorrow", 32, 0, "simulation", stamp(1)),
            ("adjust", 64, 4, "simulation", stamp(0)), ("live", 128, 0, "live", stamp(0)),
        ])
    return path


class MCPReadPanelsTest(unittest.TestCase):
    def test_read_only_mcp_and_panels(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            path = seed(data)
            issued = api.post("/api/gateway/keys", headers=headers, data={
                "name": "本地只读演练", "scopes": ["mcp_read"],
                "expires_at": (datetime.now(timezone.utc) + timedelta(minutes=5)).isoformat(),
            })
            self.assertTrue(issued.ok, "本地只读密钥签发失败")
            issued_key = issued.json()
            self.assertEqual(issued_key["key"]["scopes"], ["mcp_read"])

            def rpc(seq, method, params):
                response = api.post("/mcp", headers={"Authorization": "Bearer " + issued_key["raw_key"]},
                                    data={"jsonrpc": "2.0", "id": seq, "method": method, "params": params})
                self.assertTrue(response.ok, "本地 MCP 调用失败")
                envelope = response.json()
                self.assertTrue(envelope.get("jsonrpc") == "2.0" and envelope.get("id") == seq and "result" in envelope)
                result = envelope["result"]
                self.assertFalse(result.get("isError"), "本地 MCP 返回工具错误")
                return result

            try:
                rpc(1, "initialize", {"protocolVersion": "2025-03-26", "capabilities": {},
                                      "clientInfo": {"name": "演练客户端", "version": "1"}})
                tool_names = {tool["name"] for tool in rpc(2, "tools/list", {})["tools"]}
                listed = rpc(3, "tools/call", {"name": "list_accounts", "arguments": {"status": "active"}})["structuredContent"]
                amounts = {row["id"]: row for row in listed["items"]}
                bills = {d: rpc(4 + i, "tools/call", {"name": "get_billing_summary",
                         "arguments": {"days": d}})["structuredContent"] for i, d in enumerate((7, 1, 365))}
            finally:
                self.assertTrue(api.delete("/api/gateway/keys/" + issued_key["key"]["id"], headers=headers).ok,
                                "临时只读密钥未能回收")

            # 面板读取账号时可能校准旧缓存，先核实 MCP 完成后演练库仍保留原始值。
            with closing(sqlite3.connect(path)) as db:
                self.assertEqual(db.execute("SELECT COUNT(*) FROM gateway_keys WHERE id=?",
                                            (issued_key["key"]["id"],)).fetchone()[0], 0)
                self.assertEqual(db.execute("SELECT cu_balance FROM accounts WHERE id='tie-a'").fetchone()[0], 999)
                self.assertEqual(db.execute("SELECT remaining_cu FROM cu_batches WHERE id='expired'").fetchone()[0], 994.75)
            self.assertEqual(listed["total"], 6)
            with self.subTest(case="有效余额与稳定排序"):
                self.assertEqual([r["id"] for r in listed["items"]], [i for i, _, _ in ACCOUNTS])
            with self.subTest(case="有效和过期批次"):
                self.assertEqual((amounts["lead"]["cu_balance"], amounts["tie-a"]["cu_balance"]), (12.4321, 4.25))
            with self.subTest(case="未上报与已知零"):
                self.assertIs(amounts["unknown"].get("cu_balance_reported"), False)
                self.assertEqual(amounts["unknown"]["cu_balance"], 75)
                self.assertIs(amounts["zero"].get("cu_balance_reported"), True)
                self.assertEqual(amounts["zero"]["cu_balance"], 0)
            with self.subTest(case="微额"):
                self.assertEqual(amounts["tiny"]["cu_balance"], 0.001)
            for days, expected in ((1, 12), (7, 15), (365, 31)):
                with self.subTest(days=days):
                    bill = bills[days]
                    self.assertEqual((bill["window_days"], bill["today_cu_spent"], bill["window_cu_spent"]),
                                     (days, 12, expected))

            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    page = context.new_page()
                    errors = []
                    page.on("pageerror", lambda e: errors.append(str(e)))
                    page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)
                    for area in ("MCP设置", "账本", "账号"):
                        with self.subTest(width=width, area=area):
                            if area == "MCP设置":
                                page.goto(origin + "/#/settings?tab=gateway")
                                page.get_by_text("适配 mcp_read 只读作用域", exact=True).wait_for()
                                self.assertEqual(len(tool_names), 6)
                                for name in tool_names:
                                    page.get_by_text(name, exact=True).wait_for()
                            elif area == "账本":
                                page.goto(origin + "/#/ledger")
                                page.get_by_role("button", name="近 7 天").click()
                                for label, value in (("今日已耗算力", 12), ("近 7 天窗口消耗", 15)):
                                    card = page.locator(".nexus-card-hover").filter(has=page.get_by_text(label, exact=True))
                                    card.get_by_text(f"{value:.2f}", exact=True).wait_for()
                                self.assertEqual((bills[7]["today_cu_spent"], bills[7]["window_cu_spent"]), (12, 15))
                            else:
                                page.goto(origin + "/#/accounts")
                                page.get_by_label("账号列表排序方式").select_option("balance_desc")
                                card = page.locator(".nexus-card-hover").filter(has=page.get_by_text("微额批次", exact=True))
                                card.get_by_role("button", name="批次", exact=True).click()
                                page.get_by_role("dialog").get_by_text("0.001 / 0.001 计算单元", exact=True).wait_for()
                                page.get_by_role("button", name="关闭弹窗", exact=True).click()
                                page.get_by_role("dialog").wait_for(state="hidden")
                                aliases = [name for _, name, _ in ACCOUNTS]
                                cards = page.locator(".nexus-card-hover").filter(
                                    has=page.get_by_text("高额批次", exact=True)
                                )
                                cards.get_by_text("12.4 计算单元", exact=True).wait_for()
                                visible = page.locator(".nexus-card-hover span.truncate.font-semibold").all_text_contents()
                                order = [name for name in visible if name in aliases]
                                self.assertEqual((order[0], order[-1]), ("高额批次", "未报额度"))
                                unreported = page.locator(".nexus-card-hover").filter(has=page.get_by_text("未报额度", exact=True))
                                unreported.get_by_text("余额未公开", exact=True).wait_for()
                                self.assertEqual((amounts["lead"]["cu_balance"], amounts["tiny"]["cu_balance"]), (12.4321, 0.001))
                            self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                    self.assertFalse(errors, "面板出现浏览器错误")
                finally:
                    context.close()
        self.assertFalse(path.parent.exists(), "演练服务退出后仍有临时数据目录")


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
