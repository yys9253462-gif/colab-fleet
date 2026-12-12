"""用不同 UTC 存储格式验证账本及审计的实际分页、导出、日期显示与复制。"""
import csv
import json
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from datetime import datetime, timedelta, timezone
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


ACTION = "fixture.r63.time"
MARK = "时刻样本-"


def instant(raw):
    parsed = datetime.fromisoformat(raw.replace("Z", "+00:00"))
    return parsed if parsed.tzinfo else parsed.replace(tzinfo=timezone.utc)


def seed(data, compact=False):
    day = (datetime.now(timezone.utc) - timedelta(days=1)).date().isoformat()
    rows = [("late", day + " 08:45:00"), ("early", day + "T07:45:00Z")]
    if not compact:
        forms = [" 08:00:00", "T08:00:00Z", "T08:00:00.000Z",
                 "T08:00:00+00:00", "T08:00:00.00+00:00"]
        rows += [(f"tie-{i:02d}", day + forms[i % len(forms)]) for i in range(18)]
        rows += [("fraction-1", day + "T08:00:00.150Z"), ("fraction-2", day + "T08:00:00.900+00:00")]
    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
        db.executemany("""INSERT INTO ledger_records(id,account_id,account_alias,gpu_type,duration_minutes,
            cu_consumed,mode,note,created_at) VALUES(?, 'fixture-owner','演练账号','T4',1,0.0123,'simulation',?,?)""",
            [(key, MARK + key, raw) for key, raw in reversed(rows)])
        db.executemany("""INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
            VALUES(?, '演练主体', ?, ?, 'ok', ?, '{}', ?)""",
            [(key, ACTION, "resource-" + key, MARK + key, raw) for key, raw in rows])
    return sorted(rows, key=lambda r: (instant(r[1]), r[0]), reverse=True)


def open_view(page, origin, view, count):
    page.set_default_timeout(5000)
    if view == "账本":
        page.goto(origin + "/#/ledger")
        page.get_by_role("button", name="仿真演练", exact=True).click()
        page.get_by_text(f"共 {count} 条流水", exact=True).wait_for()
    else:
        page.goto(origin + "/#/ledger?tab=audit")
        with page.expect_response(lambda r: urlsplit(r.url).path == "/api/ledger/audit" and
                                  parse_qs(urlsplit(r.url).query).get("action") == [ACTION] and r.ok):
            page.get_by_placeholder(re.compile("按动作标识筛选")).fill(ACTION)
        page.get_by_text(f"共 {count} 条审计", exact=True).wait_for()
    page.evaluate("() => new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done)))")


class LedgerAuditTimeOrderTest(unittest.TestCase):
    def test_paging_and_download_preserve_utc_order(self):
        with simulation(BINARY) as (origin, password, browser, _, _, data):
            expected = seed(data)
            ids = [key for key, _ in expected]
            for width in (1440, 390):
                ctx = login(browser, width, origin, password)
                try:
                    for view in ("账本", "审计"):
                        with self.subTest(width=width, view=view, action="分页"):
                            page = ctx.new_page()
                            try:
                                open_view(page, origin, view, len(ids))
                                visible = page.get_by_text(re.compile("^" + MARK)).filter(visible=True)
                                def current(count):
                                    expect(visible).to_have_count(count)
                                    return [s.strip().removeprefix(MARK) for s in visible.all_inner_texts()]
                                first = current(15)
                                next_page = page.get_by_role("button", name="下一页", exact=True)
                                next_page.click()
                                second = current(len(ids) - 15)
                                page.get_by_role("button", name="上一页", exact=True).click()
                                self.assertEqual(current(15), first)
                                next_page.click()
                                self.assertEqual(current(len(ids) - 15), second)
                                combined = first + second
                                self.assertCountEqual(combined, ids)
                                self.assertLess(combined.index("late"), combined.index("early"),
                                                "同一 UTC 日 08:45 的记录排在了 07:45 之后")
                                self.assertEqual(combined, ids, "跨页同一时刻未按编号稳定倒序")
                                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                            finally:
                                page.close()
                        with self.subTest(width=width, view=view, action="下载"):
                            page = ctx.new_page()
                            try:
                                open_view(page, origin, view, len(ids))
                                title = re.compile("导出.*账单" if view == "账本" else "导出.*审计")
                                with page.expect_download() as event:
                                    page.get_by_role("button", name=title).click()
                                file = event.value
                                try:
                                    if view == "账本":
                                        with Path(file.path()).open(encoding="utf-8-sig", newline="") as stream:
                                            observed = [(r["流水编号"], r["入账时间(UTC)"]) for r in csv.DictReader(stream)]
                                    else:
                                        payload = json.loads(Path(file.path()).read_text(encoding="utf-8"))
                                        self.assertTrue(payload["sanitized"])
                                        observed = [(r["resource"].removeprefix("resource-"), r["created_at"])
                                                    for r in payload["items"]]
                                    self.assertCountEqual(observed, expected, "下载改变了原记录或 UTC 文本")
                                    self.assertEqual(observed, expected, "实际下载未按 UTC 时间和编号倒序")
                                finally:
                                    file.delete()
                            finally:
                                page.close()
                finally:
                    ctx.close()
        self.assertFalse(Path(data).exists())

    def test_dates_and_copy_use_browser_timezone(self):
        with simulation(BINARY) as (origin, password, browser, _, _, data):
            expected = seed(data, compact=True)
            shanghai = timezone(timedelta(hours=8))
            for width in (1440, 390):
                ctx = login(browser, width, origin, password)
                try:
                    for view in ("账本", "审计"):
                        for key, raw in expected:
                            with self.subTest(width=width, view=view, key=key):
                                page = ctx.new_page()
                                try:
                                    dev = ctx.new_cdp_session(page)
                                    dev.send("Emulation.setTimezoneOverride", {"timezoneId": "Asia/Shanghai"})
                                    open_view(page, origin, view, len(expected))
                                    page.evaluate("""() => Object.defineProperty(navigator.clipboard, 'writeText',
                                        {value: async txt => { window.testCopiedTime = txt; }})""")
                                    marker = page.get_by_text(MARK + key, exact=True)
                                    row = (page.locator("tbody tr").filter(has=marker) if width == 1440 else
                                           page.get_by_role("button").filter(has=marker)).filter(visible=True).first
                                    shown = row.inner_text()
                                    row.click()
                                    name = "复制算力账单流水" if view == "账本" else "复制操作审计详情"
                                    page.get_by_role("button", name=name, exact=True).filter(visible=True).click()
                                    copied = page.evaluate("window.testCopiedTime")
                                    local = instant(raw).astimezone(shanghai).strftime("%Y-%m-%d %H:%M:%S")
                                    self.assertEqual((local in shown, local in copied), (True, True),
                                                     f"UTC 原文 {raw} 应在列表和复制文本中都显示为 {local}")
                                finally:
                                    page.close()
                finally:
                    ctx.close()
        self.assertFalse(Path(data).exists())


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
