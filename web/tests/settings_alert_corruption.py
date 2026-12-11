"""告警配置部分损坏时，其他设置仍可正常使用。仅修改独立演练库。"""
import json
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


class AlertConfigurationReadTest(unittest.TestCase):
    def test_damaged_alerts_are_isolated(self):
        for width in (1440, 390):
            for case in ("告警读取和恢复", "常规保存和刷新", "备份给出提示"):
                with self.subTest(width=width, case=case), simulation(BINARY) as (origin, pwd, browser, api, headers, data):
                    database = Path(data, "nexus_v2.db")
                    self.assertTrue(api.patch("/api/settings", headers=headers, data={"site_title": "原演练名称"}).ok)

                    def write_fixture(value):
                        with closing(sqlite3.connect(database)) as db, db:
                            db.execute("""INSERT INTO system_settings(key,value_json,updated_at) VALUES('webhooks',?,CURRENT_TIMESTAMP)
                                ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json""", (value,))

                    write_fixture("{")
                    ctx = login(browser, width, origin, pwd)
                    try:
                        page = ctx.new_page()
                        if case == "告警读取和恢复":
                            page.goto(origin + "/#/settings?tab=alerts")
                            alert = page.get_by_role("alert").filter(has_text="告警通道配置")
                            expect(alert).to_be_visible(timeout=2500)
                            expect(page.get_by_text("尚未配置外部告警通知通道", exact=True)).to_have_count(0)
                            expect(page.get_by_role("button", name="新增告警通道", exact=True)).to_have_count(0)
                            write_fixture("[]")
                            page.get_by_role("button", name="重新加载", exact=True).click()
                            expect(alert).to_have_count(0)
                            expect(page.get_by_text("尚未配置外部告警通知通道", exact=True)).to_be_visible()
                        elif case == "备份给出提示":
                            page.goto(origin + "/#/settings?tab=backup")
                            with page.expect_download(timeout=4000) as download:
                                page.get_by_role("button", name=re.compile("导出并下载脱敏备份")).click()
                            snap = json.loads(Path(download.value.path()).read_text(encoding="utf-8"))
                            self.assertEqual(snap["settings"]["site_title"], "原演练名称")
                            self.assertTrue(any("告警" in warning for warning in snap.get("warnings", [])))
                            expect(page.get_by_role("status").filter(has_text="本次导出跳过")).to_contain_text("告警")
                        else:
                            page.goto(origin + "/#/settings?tab=general")
                            name = page.get_by_role("textbox", name="控制台站点名称")
                            expect(name).to_have_value("原演练名称", timeout=2500)
                            name.fill("新演练名称")
                            with page.expect_response(lambda r: r.request.method == "PATCH" and r.url == origin + "/api/settings") as saved:
                                page.get_by_role("button", name="保存设置", exact=True).click()
                            self.assertTrue(saved.value.ok)
                            page.reload()
                            expect(name).to_have_value("新演练名称")
                            with closing(sqlite3.connect(database)) as db:
                                self.assertEqual(db.execute("SELECT value_json FROM system_settings WHERE key='webhooks'").fetchone()[0], "{")
                    finally:
                        ctx.close()
                self.assertFalse(database.exists())


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
