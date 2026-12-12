"""批量治理只处理提交时仍然测活失败的节点。使用隔离本地数据库，不向代理发起请求。"""
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import expect
from browser_simulation import login, simulation


class FailedProxyBatchTest(unittest.TestCase):
    def test_recovered_nodes_survive_stale_list_and_confirmation(self):
        with simulation(BINARY) as (origin, password, browser, _, _, data):
            for width in (1440, 390):
                ctx = login(browser, width, origin, password)
                try:
                    for action in ("delete", "disable"):
                        with self.subTest(width=width, action=action):
                            page = ctx.new_page()
                            page.set_default_timeout(8000)
                            try:
                                with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db:
                                    self.check(page, origin, db, action)
                            finally:
                                page.close()
                finally:
                    ctx.close()

    def check(self, page, origin, db, action):
        with db:
            db.execute("DELETE FROM proxy_nodes WHERE subscription_id='fixture'")
            db.execute("DELETE FROM proxy_subscriptions WHERE id='fixture'")
            db.execute("""INSERT INTO proxy_subscriptions(id,name,source_type,created_at,updated_at,node_count,region_count)
                          VALUES('fixture','演练订阅','raw',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,4,1)""")
            db.executemany("""INSERT INTO proxy_nodes(id,subscription_id,name,protocol,server,port,enabled,last_test_ok,created_at,updated_at)
                VALUES(?,'fixture',?,'http','127.0.0.1',18080,1,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""",
                           [(key, name, int(key == "other")) for key, name in
                            [("recovered","已恢复"),("changed","待复测"),("bad","仍失败"),("other","其他节点")]])
        mutations = []
        page.on("request", lambda r: mutations.append(r.method)
                if r.url.startswith(origin + "/api/proxies/nodes/") and r.method != "GET" else None)
        page.goto(origin + "/#/proxies")
        remove = action == "delete"
        trigger = page.get_by_role("button", name=re.compile("一键清理异常" if remove else "一键停用异常"))
        expect(trigger).to_be_visible()
        if remove:
            trigger.click()
            trigger = page.get_by_role("dialog").get_by_role("button", name="确认批量清理")
            expect(trigger).to_be_visible()
        # 模拟另一窗口先完成一次测活和一次订阅配置更新。新失败的其他节点也不属于原选择。
        with db:
            db.execute("UPDATE proxy_nodes SET last_test_ok=1 WHERE id='recovered'")
            db.execute("UPDATE proxy_nodes SET last_test_ok=NULL WHERE id='changed'")
            db.execute("UPDATE proxy_nodes SET last_test_ok=0 WHERE id='other'")
        with page.expect_response(lambda r: "/api/proxies/overview" in r.url and r.ok):
            trigger.click()
        actual = dict(db.execute("SELECT id,enabled FROM proxy_nodes WHERE subscription_id='fixture'"))
        expected = {"changed": 1, "recovered": 1, "other": 1}
        if not remove:
            expected["bad"] = 0
        print(action, "写请求", len(mutations), "剩余", sorted(actual), flush=True)
        self.assertEqual(actual, expected)
        self.assertEqual(mutations, ["POST"])
        self.assertEqual(db.execute("SELECT node_count FROM proxy_subscriptions WHERE id='fixture'").fetchone()[0],
                         len(expected))
        expect(page.get_by_test_id("nexus-toast-stack")).to_contain_text("跳过 2 个")


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
