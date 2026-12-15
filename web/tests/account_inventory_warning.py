"""验证没有本地卡时，账号和显卡池均持续展示来自账号接口的漏费提示。"""
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import expect
from browser_simulation import login, simulation


class InventoryWarningTest(unittest.TestCase):
    def test_warning_survives_navigation_and_clears(self):
        with simulation(BINARY) as (origin, password, browser, *rest):
            with closing(sqlite3.connect(Path(rest[-1]) / "nexus_v2.db")) as db, db:
                db.execute("""INSERT INTO accounts(id,alias,email,created_at,updated_at)
                    VALUES('missing','A1','demo@example.invalid',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""")
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        page = ctx.new_page()
                        issues = []
                        page.on("pageerror", lambda error: issues.append(type(error).__name__))
                        show = True

                        def report(route):
                            data = route.fetch().json()
                            if show:
                                data["items"][0]["inventory_warning"] = "上次对账 2.73 CU/时，无法自动定位，请人工终止。"
                            route.fulfill(json=data)

                        page.route(origin + "/api/accounts", report)
                        for path in ("accounts", "gpu-pool"):
                            page.goto(origin + "/#/" + path)
                            alert = page.get_by_role("alert").filter(has_text="2.73 CU/时")
                            expect(alert).to_be_visible()
                            expect(alert).to_contain_text("人工终止")
                            expect(alert.get_by_role("link")).to_have_attribute("href", "https://colab.research.google.com/")
                            assert page.evaluate("document.documentElement.scrollWidth <= innerWidth")
                        show = False
                        with page.expect_response(lambda r: r.url == origin + "/api/accounts"):
                            page.reload()
                        expect(alert).to_have_count(0)
                        self.assertFalse(issues)
                    finally:
                        ctx.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
