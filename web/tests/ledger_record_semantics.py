"""用真实临时账本、浏览器复制动作与实际 CSV 下载核对有符号流水。"""
import csv
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from datetime import datetime, timezone
from pathlib import Path
from urllib.parse import parse_qs, quote, urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


# 编号、账号、卡型、分钟、用量、单独的余额调整、备注。
ROWS = (
    ("usage", "a", "T4-16GB", 8, .1234, 0, "甲的演练用量"),
    ("offset", "a", "", 0, -.0123, 0, "停机估算冲回（谷歌尚未出账，余额同步回补 0.0123 CU）"),
    ("unattributed", "b", "", 0, .2345, 0, "未归属显卡的演练实扣"),
    ("up", "a", "", 0, 0, 1.2345, "演练余额校准甲"),
    ("down", "b", "", 0, 0, -2.3456, "演练余额校准乙"),
    ("other", "b", "L4-24GB", 12, 2.5678, 0, "乙的演练用量"),
)


def seed(data):
    stamp = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
        db.executemany("INSERT INTO accounts(id,alias,email,created_at,updated_at) VALUES(?,?,?,?,?)",
                       [(k, "演练" + k, k + "@example.invalid", stamp, stamp) for k in ("a", "b")])
        db.executemany("""INSERT INTO ledger_records(id,account_id,account_alias,gpu_type,duration_minutes,cu_consumed,
                           balance_adjustment_cu,note,mode,created_at) VALUES(?,?,?,?,?,?,?,?,'simulation',?)""",
                       [(i, owner, "演练" + owner, gpu, mins, used, adj, note, stamp)
                        for i, owner, gpu, mins, used, adj, note in ROWS])


def open_ledger(page, origin):
    page.set_default_timeout(4500)
    page.goto(origin + "/#/ledger")
    page.get_by_role("button", name="仿真演练", exact=True).click()
    page.get_by_role("button", name="近 7 天", exact=True).click()
    page.get_by_text(f"共 {len(ROWS)} 条流水", exact=True).wait_for()


def download(page):
    with page.expect_download() as event, page.expect_response(lambda r: "/api/ledger/export.csv?" in r.url) as saved:
        page.get_by_role("button", name=re.compile("导出.*账单")).click()
    assert saved.value.ok, "正式 CSV 路由没有成功"
    file = event.value
    try:
        with Path(file.path()).open(encoding="utf-8-sig", newline="") as stream:
            return list(csv.DictReader(stream))
    finally:
        file.delete()


class LedgerRecordSemanticsTest(unittest.TestCase):
    def test_signed_rows_copy_and_csv_match(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            seed(data)
            listed = api.get("/api/ledger/records?mode=simulation&days=7&limit=50", headers=headers)
            self.assertTrue(listed.ok)
            by_id = {r["id"]: r for r in listed.json()["items"]}
            for width in (1440, 390):
                ctx = login(browser, width, origin, password)
                try:
                    page = ctx.new_page()
                    open_ledger(page, origin)
                    page.evaluate("""() => {Object.defineProperty(navigator.clipboard, 'writeText', {
                      value: async value => {window.copiedLedgerRow = value;}
                    });}""")
                    errors = []
                    page.on("pageerror", lambda _: errors.append(True))
                    exported = {r["流水编号"]: r for r in download(page)}
                    for key, _, _, _, used, adjustment, note in ROWS:
                        with self.subTest(width=width, row=key):
                            self.assertEqual(by_id[key]["cu_consumed"], used)
                            self.assertEqual(by_id[key].get("balance_adjustment_cu", 0), adjustment)
                            self.assertEqual(exported[key]["消耗计算单元(CU)"], f"{used:.4f}")
                            self.assertEqual(exported[key]["余额校准调整(CU)"], f"{adjustment:.4f}")
                            page.evaluate("window.copiedLedgerRow = ''")
                            marker = page.get_by_text(note, exact=True)
                            row = (page.locator("tbody tr").filter(has=marker) if width == 1440 else
                                   page.get_by_role("button").filter(has=marker)).filter(visible=True).first
                            shown = row.inner_text().replace(note, "").replace("−", "-")
                            row.click()
                            page.get_by_role("button", name="复制算力账单流水", exact=True).filter(visible=True).click()
                            copied = page.evaluate("window.copiedLedgerRow")
                            self.assertTrue(copied.endswith(note), "复制操作未保留该行备注")
                            compact = copied.removesuffix(note).replace("−", "-")
                            if key == "offset":
                                self.assertRegex(shown, "冲回|冲减", "负消费流水未标明是在冲回用量")
                                self.assertNotIn("余额实扣", shown, "将停机估算冲回标作了一笔新实扣")
                                self.assertRegex(compact, "冲回|冲减", "复制文本没有流水性质，仅备注中有冲回说明")
                            elif adjustment:
                                self.assertRegex(shown, "校准|调[整增减]|核减|补录")
                                self.assertNotRegex(shown, "停机估算冲回|余额实扣")
                            elif key == "usage":
                                self.assertIn("T4-16GB", shown)
                            signed = f"+{adjustment:.4f}" if adjustment > 0 else f"{adjustment or used:.4f}"
                            for text in (shown, compact):
                                self.assertIn(signed + " 计算单元", text, "展示或复制金额与账本四位小数不符")
                    self.assertFalse(errors)
                    self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                finally:
                    ctx.close()
        self.assertFalse(Path(data).exists())

    def test_unassigned_gpu_filters_records_and_download(self):
        with simulation(BINARY) as (origin, password, browser, _, _, data):
            seed(data)
            for width in (1440, 390):
                ctx = login(browser, width, origin, password)
                try:
                    for case in ("分布下钻", "下拉", "账号与未关联", "已知显卡"):
                        with self.subTest(width=width, case=case):
                            page = ctx.new_page()
                            try:
                                open_ledger(page, origin)
                                self.filter_case(page, case)
                            finally:
                                page.close()
                finally:
                    ctx.close()
        self.assertFalse(Path(data).exists())

    def filter_case(self, page, case):
        gpu = page.get_by_label("按显卡档位筛选账单流水")
        if case == "已知显卡":
            gpu.select_option("T4-16GB")
            wanted = {"usage"}
        else:
            if case == "分布下钻":
                page.get_by_role("tab", name="按显卡", exact=True).click()
                page.get_by_role("button", name=re.compile("未知显卡|未关联显卡")).click()
                self.assertTrue(gpu.input_value(), "点击没有 GPU 的分布后仍选中全部显卡")
            else:
                options = gpu.locator("option").filter(has_text=re.compile("未关联显卡|未知显卡"))
                self.assertEqual(options.count(), 1, "缺少可识别的无显卡档位筛选项")
                self.assertTrue(options.first.get_attribute("value"), "无关联显卡与全部显卡共用了空值")
                gpu.select_option(options.first.get_attribute("value"))
            if case == "账号与未关联":
                page.get_by_label("按账号筛选账单流水").select_option("a")
            wanted = {key for key, owner, kind, *_ in ROWS if kind == "" and (case != "账号与未关联" or owner == "a")}
        page.get_by_text(f"共 {len(wanted)} 条流水", exact=True).wait_for()
        for key, *_, note in ROWS:
            self.assertEqual(page.get_by_text(note, exact=True).filter(visible=True).count(), int(key in wanted))
        self.assertEqual({r["流水编号"] for r in download(page)}, wanted)
        page.get_by_role("button", name="重置筛选", exact=True).click()
        expect(gpu).to_have_value("")
        page.get_by_text(f"共 {len(ROWS)} 条流水", exact=True).wait_for()
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))

    def test_unassigned_pagination_and_literal_gpu_name(self):
        with simulation(BINARY) as (origin, password, browser, _, _, data):
            seed(data)
            stamp = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                db.executemany("INSERT INTO ledger_records(id,gpu_type,cu_consumed,mode,note,created_at) VALUES(?,?,1,'simulation',?,?)",
                               [(f"page-{i:02d}", "", f"分页无卡{i}", stamp) for i in range(18)] +
                               [("literal-gpu", "未关联显卡", "同名但确有档位", stamp)])
            expected = {r[0] for r in ROWS if not r[2]} | {f"page-{i:02d}" for i in range(18)}
            for width in (1440, 390):
                with self.subTest(width=width), login(browser, width, origin, password) as ctx:
                    page = ctx.new_page()
                    reads = []
                    page.on("request", lambda r: reads.append(parse_qs(urlsplit(r.url).query))
                            if urlsplit(r.url).path in ("/api/ledger/records", "/api/ledger/export.csv") else None)
                    page.goto(origin + "/#/ledger?gpu=" + quote("未关联显卡"))
                    page.get_by_role("button", name="仿真演练", exact=True).click()
                    page.get_by_text("共 1 条流水", exact=True).wait_for()
                    self.assertEqual([r["流水编号"] for r in download(page)], ["literal-gpu"])
                    self.assertEqual(reads[-1].get("gpu_type"), ["未关联显卡"])
                    self.assertNotIn("gpu_unassigned", reads[-1])
                    page.get_by_role("button", name="重置筛选", exact=True).click()
                    page.get_by_text("共 25 条流水", exact=True).wait_for()
                    self.assertFalse({"gpu_type", "gpu_unassigned"} & reads[-1].keys())
                    page.get_by_role("button", name="下一页", exact=True).click()
                    page.get_by_text(re.compile(r"第\s*2\s*/")).wait_for()
                    gpu = page.get_by_label("按显卡档位筛选账单流水")
                    option = gpu.locator("option").filter(has_text=re.compile(r"^未关联显卡$"))
                    self.assertEqual(option.count(), 1, "真实同名档位必须与不关联显卡的选项区分")
                    with page.expect_response(lambda r: urlsplit(r.url).path == "/api/ledger/records"
                                              and parse_qs(urlsplit(r.url).query).get("gpu_unassigned") == ["true"]
                                              and parse_qs(urlsplit(r.url).query).get("offset") == ["0"]) as first:
                        gpu.select_option(option.get_attribute("value"))
                    page.get_by_text(f"共 {len(expected)} 条流水", exact=True).wait_for()
                    first_ids = {item["id"] for item in first.value.json()["items"]}
                    with page.expect_response(lambda r: urlsplit(r.url).path == "/api/ledger/records"
                                              and parse_qs(urlsplit(r.url).query).get("offset") == ["15"]) as second:
                        page.get_by_role("button", name="下一页", exact=True).click()
                    second_ids = {item["id"] for item in second.value.json()["items"]}
                    self.assertFalse(first_ids & second_ids)
                    self.assertEqual(first_ids | second_ids, expected)
                    self.assertEqual({r["流水编号"] for r in download(page)}, expected)
                    self.assertEqual(reads[-1].get("gpu_unassigned"), ["true"])
                    self.assertNotIn("gpu_type", reads[-1])
        self.assertFalse(Path(data).exists())


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
