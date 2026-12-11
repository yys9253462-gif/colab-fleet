"""核对切换筛选前已发起的审计导出，包括数据库在途新增的记录。"""
import json
import re
import sqlite3
import sys
import time
import unittest
from contextlib import closing
from datetime import datetime, timedelta, timezone
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from playwright.sync_api import expect
from browser_simulation import login, simulation


class AuditExportSnapshotTest(unittest.TestCase):
    def test_download_keeps_original_window_filters_and_rows(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, _, _, data):
                database = Path(data, "nexus_v2.db")
                today = datetime.now(timezone.utc).replace(hour=0, minute=0, second=0, microsecond=0)
                def stamp(days):
                    return (today - timedelta(days=days)).strftime("%Y-%m-%dT12:00:00Z")

                insert = """INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
                            VALUES(?, '演练', ?, ?, ?, '演练操作', '{"fixture":"不导出的内部备注"}', ?)"""
                expected = [f"目标记录-{i:03d}" for i in range(250)]
                with closing(sqlite3.connect(database)) as db, db:
                    db.executemany(insert, [(f"log-{i:03d}", "fixture.export", resource, "ok", stamp(1 if i < 2 else 15))
                                            for i, resource in enumerate(expected)])
                    db.execute(insert, ("other-action", "fixture.skip", "其他动作", "ok", stamp(1)))
                    db.execute(insert, ("other-status", "fixture.export", "其他状态", "failed", stamp(1)))
                ctx = login(browser, width, origin, password)
                try:
                    page = ctx.new_page()
                    errors, held, export_requests = [], [], []
                    page.on("pageerror", lambda e: errors.append(str(e)))
                    page.goto(origin + "/#/ledger?tab=audit")
                    action = page.get_by_placeholder(re.compile("按动作标识筛选"))
                    action.fill("fixture.export")
                    status = page.get_by_label("按执行状态筛选审计日志")
                    with page.expect_response(lambda r: "/api/ledger/audit?" in r.url and "action=fixture.export" in r.url and "status=ok" in r.url):
                        status.select_option("ok")

                    def intercept(route):
                        url = urlsplit(route.request.url)
                        query = parse_qs(url.query)
                        if url.path.endswith("/audit/export") or query.get("limit") == ["200"]:
                            export_requests.append(url)
                            if len(export_requests) == 1:
                                held.append((route, route.fetch()))
                                return
                        route.continue_()

                    page.route("**/api/ledger/audit**", intercept)
                    with page.expect_request(lambda r: "/api/ledger/audit/export" in r.url or "limit=200" in r.url):
                        page.get_by_role("button", name=re.compile("导出.*审计")).click()
                    deadline = time.monotonic() + 5
                    while not held and time.monotonic() < deadline:
                        page.wait_for_timeout(10)
                    self.assertTrue(held, "未取得要校验的首批导出结果")
                    with closing(sqlite3.connect(database)) as db, db:
                        db.execute(insert, ("late", "fixture.export", "点击导出后的新增", "ok", stamp(0)))
                    page.get_by_role("button", name=re.compile("近\\s*7\\s*天")).click()
                    action.fill("fixture.skip")
                    route, response = held[0]
                    with page.expect_download() as downloading:
                        route.fulfill(response=response)
                    downloaded = downloading.value
                    try:
                        payload = json.loads(Path(downloaded.path()).read_text(encoding="utf-8"))
                        self.assertEqual((payload["window_days"], payload["total"], len(payload["items"])), (30, 250, 250))
                        self.assertIn("30天", downloaded.suggested_filename)
                        self.assertTrue(payload["sanitized"])
                        self.assertEqual(set(payload), {"exported_at", "window_days", "total", "sanitized", "items"})
                        self.assertCountEqual([item["resource"] for item in payload["items"]], expected)
                        self.assertTrue(all(set(item) == {"created_at", "actor", "action", "resource", "status", "detail"} for item in payload["items"]))
                        self.assertEqual(len(export_requests), 1)
                        self.assertFalse(errors)
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                    finally:
                        downloaded.delete()
                finally:
                    ctx.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
