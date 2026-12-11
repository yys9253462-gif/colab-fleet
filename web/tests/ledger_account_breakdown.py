"""以隔离演练库验证账本账号分布、流水下钻和 UTC 自然日 CSV。"""

import csv
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from datetime import datetime, timedelta, timezone
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


def seed(data):
    day = datetime.now(timezone.utc).replace(hour=0, minute=0, second=0, microsecond=0)

    def stamp(days, hour=0):
        return (day + timedelta(days=days, hours=hour)).strftime("%Y-%m-%dT%H:%M:%SZ")

    rows = [
        ("old", "owner", "原始别名", 2, stamp(-3), "simulation"),
        ("renamed", "owner", "最新别名", 4, stamp(-1), "simulation"),
        ("retired-old", "retired", "退役原名", 5, stamp(-3), "simulation"),
        ("retired-last", "retired", "退役末名", 6, stamp(-1), "simulation"),
        ("legacy-a", None, "历史甲组", 3, stamp(-2), "simulation"),
        ("legacy-b", "", "历史乙组", 7, stamp(-2), "simulation"),
        ("legacy-empty", None, "", 8, stamp(-2), "simulation"),
        ("start", "window", "窗口账号", 9, stamp(-6).replace("T", " ").removesuffix("Z"), "simulation"),
        ("yesterday", "window", "窗口账号", 1, stamp(-1, 12), "simulation"),
        ("today", "window", "窗口账号", 1, stamp(0), "simulation"),
        ("before", "window", "窗口账号", 16, stamp(-7, 23), "simulation"),
        ("future", "window", "窗口账号", 32, stamp(1), "simulation"),
        ("other-mode", "retired", "其他口径", 64, stamp(0), "live"),
    ]
    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
        db.execute("""INSERT INTO accounts(id,alias,email,created_at,updated_at)
                      VALUES('owner','原始别名','ledger@example.invalid',?,?)""", (stamp(-4), stamp(-4)))
        db.executemany("""INSERT INTO ledger_records(id,account_id,account_alias,cu_consumed,created_at,mode,gpu_type,note)
                          VALUES(?,?,?,?,?,?,'T4',?)""", [(*row, "凭条-" + row[0]) for row in rows])
        db.execute("UPDATE accounts SET alias='最新别名', updated_at=? WHERE id='owner'", (stamp(-1),))
    return {row[0] for row in rows} - {"before", "future", "other-mode"}


class LedgerAccountBreakdownTest(unittest.TestCase):
    def test_account_rows_drill_and_csv(self):
        with simulation(BINARY) as (origin, password, browser, _, _, data):
            csv_ids = seed(data)
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("改名账号", "无编号历史", "七天导出"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check(page, origin, case, csv_ids)
                            finally:
                                page.close()
                finally:
                    context.close()

    def check(self, page, origin, case, csv_ids):
        errors = []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)
        page.goto(origin + "/#/ledger")
        page.locator("#main-content").get_by_role("button", name="仿真演练", exact=True).click()
        page.get_by_role("button", name="近 7 天", exact=True).click()
        page.get_by_role("tab", name="按账号", exact=True).click()
        panel = page.locator("section").filter(has=page.get_by_role("heading", name="消耗结构分布", exact=True))
        panel.get_by_text("历史甲组", exact=True).wait_for()
        account = page.get_by_role("combobox", name="按账号筛选账单流水")
        if case == "改名账号":
            entries = panel.get_by_role("button", name=re.compile("原始别名|最新别名"))
            # 旧页面两行都可点，每次都能看到同一编号的两条流水。
            n = entries.count()
            for entry in entries.all():
                entry.click()
                expect(account).to_have_value("owner")
                page.get_by_text("共 2 条流水", exact=True).wait_for()
                for note in ("凭条-old", "凭条-renamed"):
                    self.assertTrue(page.get_by_text(note, exact=True).filter(visible=True).first.is_visible())
                page.get_by_role("button", name="重置筛选", exact=True).click()
                expect(account).to_have_value("")
            self.assertEqual(n, 1, f"同一账号有 {n} 个入口，每个都指向相同的两条流水")
            self.assertIn("最新别名", entries.inner_text())
            self.assertIn("6.00 计算单元", entries.inner_text())
            self.assertIn("2 笔", entries.inner_text())
            self.assertEqual(account.locator('option[value="owner"]').count(), 1)
            self.assertEqual(panel.get_by_role("button", name=re.compile("退役原名")).count(), 0)
            retired = panel.get_by_role("button", name=re.compile("退役末名"))
            self.assertIn("11.00 计算单元", retired.inner_text())
            retired.click()
            expect(account).to_have_value("retired")
            page.get_by_text("共 2 条流水", exact=True).wait_for()
            for note in ("凭条-retired-old", "凭条-retired-last"):
                page.get_by_text(note, exact=True).filter(visible=True).first.wait_for()
        elif case == "无编号历史":
            fake = panel.get_by_role("button", name=re.compile("历史[甲乙]组"))
            if fake.count():
                first = fake.first
                selected = first.get_attribute("title")
                first.click()
                self.fail(f"无编号历史被渲染成可点击行：标题={selected}，点击后筛选值={account.input_value()!r}")
            for label in ("历史甲组", "历史乙组", "未知账号"):
                self.assertTrue(panel.get_by_text(label, exact=True).is_visible())
            self.assertEqual(panel.locator('[aria-pressed="true"]').count(), 0)
            self.assertEqual(account.locator('option[value=""]').count(), 1, "空筛选值只应属于全部账号")
            self.assertEqual(account.locator("option").filter(has_text=re.compile("历史[甲乙]组")).count(), 0)
        else:
            with page.expect_download() as downloading:
                page.get_by_role("button", name="导出账单", exact=True).click()
            download = downloading.value
            self.assertIn("simulation-7天", download.suggested_filename)
            with Path(download.path()).open(encoding="utf-8-sig", newline="") as stream:
                records = list(csv.DictReader(stream))
            self.assertCountEqual([r["流水编号"] for r in records], csv_ids)
            self.assertEqual({r["运行口径"] for r in records}, {"simulation"})
            download.delete()
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        self.assertFalse(errors, errors)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
