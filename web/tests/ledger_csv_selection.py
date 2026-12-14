"""在隔离账本实际下载 CSV，对照当前明细和点击时的窗口。"""

import codecs
import csv
import io
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from datetime import datetime, timedelta, timezone
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from browser_simulation import login, simulation


class LedgerCSVSelectionTest(unittest.TestCase):
    def test_csv_reports_truncated_export(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                db.executemany("""INSERT INTO ledger_records(id,account_id,account_alias,gpu_type,cu_consumed,mode,created_at)
                                  VALUES(?,?,?,'T4',1,'simulation',CURRENT_TIMESTAMP)""",
                               [(f"fixture-{i}", "A" if i < 5000 else "B", "甲" if i < 5000 else "乙")
                                for i in range(5001)])
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for owner, matched in (("", 5001), ("A", 5000), ("B", 1)):
                        with self.subTest(width=width, matched=matched):
                            page = context.new_page()
                            page.set_default_timeout(6500)
                            page.goto(origin + "/#/ledger")
                            scope = page.get_by_role("group", name="计量口径", exact=True)
                            scope.get_by_role("button", name="仿真演练", exact=True).click()
                            page.get_by_role("button", name="近 7 天", exact=True).click()
                            if owner:
                                page.get_by_label("按账号筛选账单流水").select_option(owner)
                            page.get_by_text(f"共 {matched} 条流水", exact=True).wait_for()
                            stack = page.get_by_test_id("nexus-toast-stack")
                            with page.expect_download() as event, page.expect_response(
                                    lambda r: "/api/ledger/export.csv?" in r.url) as response:
                                page.get_by_role("button", name=re.compile("导出.*账单")).click()
                            download = event.value
                            try:
                                with Path(download.path()).open(encoding="utf-8-sig", newline="") as stream:
                                    records = list(csv.DictReader(stream))
                            finally:
                                download.delete()
                            n = min(5000, matched)
                            stack.get_by_text(re.compile("账单.*导出")).first.wait_for()
                            notice = stack.inner_text().replace(",", "")
                            actual = (len(records), response.value.headers.get("x-nexus-exported-rows"),
                                      response.value.headers.get("x-nexus-matched-rows"),
                                      f"{n} 条" in notice, f"{matched} 条" in notice)
                            self.assertEqual(actual, (n, str(n), str(matched), True, True),
                                             "实下载行数、导出/匹配响应头或页面数量提示不符")
                            if matched > n:
                                self.assertIn("部分", notice)
                            if owner:
                                self.assertIn("筛选", notice)
                finally:
                    context.close()
            with self.subTest(case="空结果"):
                empty = api.get("/api/ledger/export.csv?account_id=missing&mode=simulation", headers=headers)
                self.assertTrue(empty.ok)
                self.assertEqual((empty.headers.get("x-nexus-exported-rows"), empty.headers.get("x-nexus-matched-rows")),
                                 ("0", "0"))
        self.assertFalse(Path(data).exists())

    def test_csv_matches_selection(self):
        with simulation(BINARY) as (origin, password, browser, _, _, data):
            day = datetime.now(timezone.utc).replace(hour=0, minute=0, second=0, microsecond=0)
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                for rid, account, gpu, mode, age in [
                    ("A-T4", "A", "T4", "simulation", 0), ("A-L4", "A", "L4", "simulation", 1),
                    ("B-T4", "B", "T4", "simulation", 2), ("B-L4", "B", "L4", "simulation", 3),
                    ("较旧流水", "A", "T4", "simulation", 9), ("其他口径", "A", "T4", "live", 0),
                ]:
                    db.execute("""INSERT INTO ledger_records(id,account_id,account_alias,gpu_type,cu_consumed,mode,note,created_at)
                                  VALUES(?,?,?,?,1,?,?,?)""", (rid, account, "合成账号" + account, gpu, mode,
                                  "原始凭条-" + rid, (day - timedelta(days=age)).strftime("%Y-%m-%dT12:00:00Z")))
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case, account, gpu in (("无筛选", "", ""), ("只选账号", "A", ""),
                                               ("只选卡型", "", "L4"), ("双筛", "A", "T4"),
                                               ("等待期间切换", "", ""), ("等待期间重置筛选", "A", "T4")):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check(page, origin, case, account, gpu)
                            finally:
                                page.close()
                finally:
                    context.close()
        self.assertFalse(Path(data).exists(), "演练数据目录未清理")

    def check(self, page, origin, case, account, gpu):
        pending, errors = [], []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)
        page.goto(origin + "/#/ledger")
        scope = page.get_by_role("group", name="计量口径", exact=True)
        scope.get_by_role("button", name="仿真演练", exact=True).click()
        page.get_by_role("button", name="近 7 天", exact=True).click()
        account_select = page.get_by_label("按账号筛选账单流水")
        gpu_select = page.get_by_label("按显卡档位筛选账单流水")
        if account:
            account_select.select_option(account)
        if gpu:
            gpu_select.select_option(gpu)
        ids = {f"{a}-{g}" for a in ("A", "B") for g in ("T4", "L4") if (not account or a == account) and (not gpu or g == gpu)}
        page.get_by_text(f"共 {len(ids)} 条流水", exact=True).wait_for()
        for rid in ids:
            page.get_by_text("原始凭条-" + rid, exact=True).filter(visible=True).first.wait_for()
        button = page.get_by_role("button", name=re.compile("导出.*账单"))
        label = button.inner_text()

        def delay(route):
            # 先让真实接口生成 CSV，仅延迟响应交付。
            pending.append((route, route.fetch()))
            page.evaluate("document.documentElement.dataset.csvHeld = 'yes'")

        page.route("**/api/ledger/export.csv?*", delay)
        midnight = page.evaluate("() => new Date(2029, 3, 10, 23, 59, 59).toISOString()")
        page.clock.set_fixed_time(midnight)
        with page.expect_request(lambda r: "/api/ledger/export.csv?" in r.url):
            button.click()
        page.locator('html[data-csv-held="yes"]').wait_for(state="attached", timeout=5000)
        if case.startswith("等待期间"):
            if account or gpu:
                page.get_by_role("button", name="重置筛选", exact=True).click()
            page.get_by_role("button", name="近 90 天", exact=True).click()
            scope.get_by_role("button", name="真实云端", exact=True).click()
            page.clock.set_fixed_time(datetime.fromisoformat(midnight.replace("Z", "+00:00")) + timedelta(seconds=2))
        route, resp = pending[0]
        self.assertTrue(resp.ok)
        with page.expect_download() as event:
            route.fulfill(response=resp)
        download = event.value
        try:
            raw = Path(download.path()).read_bytes()
            self.assertTrue(raw.startswith(codecs.BOM_UTF8) and not raw.startswith(codecs.BOM_UTF8 * 2))
            exported = list(csv.DictReader(io.StringIO(raw.decode("utf-8-sig"), newline="")))
            self.assertCountEqual([r["流水编号"] for r in exported], ids)
            self.assertEqual({r["运行口径"] for r in exported}, {"simulation"})
            self.assertIn("simulation-7天", download.suggested_filename)
            self.assertTrue(download.suggested_filename.endswith("-20290410.csv"), download.suggested_filename)
            qs = parse_qs(urlsplit(route.request.url).query)
            self.assertEqual(qs.get("account_id", [""])[0], account)
            self.assertEqual(qs.get("gpu_type", [""])[0], gpu)
            if account or gpu:
                self.assertIn("筛选", label)
                self.assertIn("筛选", download.suggested_filename)
            else:
                self.assertEqual(label.strip(), "导出账单")
        finally:
            download.delete()
        self.assertFalse(errors, "意外浏览器错误")
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
