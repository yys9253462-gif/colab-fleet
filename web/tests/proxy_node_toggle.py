"""两个演练代理节点分别切换启停时的操作状态和失败重试。"""

import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


NAMES = ("演练节点甲", "演练节点乙", "演练节点丙")


class ProxyNodeToggleTest(unittest.TestCase):
    def test_concurrent_toggles(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                db.execute("""INSERT INTO proxy_subscriptions(id,name,source_type,created_at,updated_at)
                              VALUES('fixture','演练订阅','raw',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""")
                db.executemany("""INSERT INTO proxy_nodes(id,subscription_id,name,protocol,server,port,created_at,updated_at)
                                  VALUES(?,'fixture',?,'http','127.0.0.1',18080,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""",
                               [(f"local-{i}", name) for i, name in enumerate(NAMES)])
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for fail_first in (False, True):
                        with self.subTest(width=width, fail_first=fail_first):
                            for i, name in enumerate(NAMES):
                                result = api.patch(f"/api/proxies/nodes/local-{i}", headers=headers, data={"name": name, "enabled": True})
                                self.assertTrue(result.ok)
                            page = context.new_page()
                            try:
                                self.check(page, origin, width, fail_first, api, headers)
                            finally:
                                page.close()
                finally:
                    context.close()

    def check(self, page, origin, width, fail_first, api, headers):
        held, requests, errors = {}, [], []
        page.on("pageerror", lambda exc: errors.append(str(exc)))
        page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)

        def hold(route):
            node = route.request.url.rsplit("/", 1)[-1]
            if route.request.method != "PATCH" or node not in ("local-0", "local-1"):
                self.fail("演练页面意外发起了启停以外的节点操作")
            requests.append((node, route.request.post_data_json))
            if node in held:
                route.continue_()
            else:
                held[node] = (route, None if fail_first and node == "local-0" else route.fetch())

        page.route("**/api/proxies/nodes/*", hold)
        page.goto(origin + "/#/proxies")

        def row(name):
            anchor = page.get_by_text(name, exact=True).filter(visible=True)
            return anchor.locator("xpath=ancestor::tr[1]" if width >= 768 else
                                  "xpath=ancestor::div[contains(@class,'bg-nexus-elevated/45')][1]")

        def toggle(name):
            return row(name).get_by_role("button", name=re.compile("^(停用|启用)$"))

        def release(i):
            key = f"local-{i}"
            route, response = held[key]
            with page.expect_response(lambda r: r.request.method == "PATCH" and r.url.endswith("/" + key)):
                if response is None:
                    route.fulfill(status=503, json={"detail": "演练修改暂时失败"})
                else:
                    self.assertTrue(response.ok)
                    route.fulfill(response=response)

        for i in (0, 1):
            with page.expect_request(lambda r: r.method == "PATCH" and r.url.endswith(f"/local-{i}")):
                toggle(NAMES[i]).click()
        expect(toggle(NAMES[1])).to_be_disabled()
        during_both = (toggle(NAMES[0]).is_disabled(), toggle(NAMES[1]).is_disabled(), toggle(NAMES[2]).is_enabled())
        release(0)
        toast = page.get_by_test_id("nexus-toast-stack")
        toast.get_by_text(re.compile("演练修改暂时失败" if fail_first else "节点「演练节点甲」已停用")).wait_for()
        named_error = not fail_first or "演练节点甲" in toast.inner_text()
        expect(toggle(NAMES[0])).to_be_enabled()
        during_second = (toggle(NAMES[1]).is_disabled(), toggle(NAMES[2]).is_enabled())
        if fail_first:
            self.assertTrue(row(NAMES[0]).get_by_text("已启用", exact=True).is_visible())
            with page.expect_response(lambda r: r.request.method == "PATCH" and r.url.endswith("/local-0") and r.ok):
                toggle(NAMES[0]).click()
        # 乙的停用已在服务端成功但回执仍挂起。另一个管理请求更名，迟到的回执不能把新名改回。
        changed = api.patch("/api/proxies/nodes/local-1", headers=headers, data={"name": "演练乙新名"})
        self.assertTrue(changed.ok)
        release(1)
        row("演练乙新名").get_by_text("已停用", exact=True).wait_for()
        row(NAMES[0]).get_by_text("已停用", exact=True).wait_for()
        self.assertEqual((during_both, during_second), ((True, True, True), (True, True)),
                         "两项进行中以及甲返回后，操作按钮未按各自节点锁定")
        self.assertTrue(named_error, "并行修改失败时未指出发生错误的节点")
        self.assertTrue(toggle("演练乙新名").is_enabled())
        self.assertTrue(toggle(NAMES[2]).is_enabled())
        expected = [("local-0", {"enabled": False}), ("local-1", {"enabled": False})]
        if fail_first:
            expected.append(("local-0", {"enabled": False}))
        self.assertEqual(requests, expected)
        page.reload()
        row("演练乙新名").get_by_text("已停用", exact=True).wait_for()
        row(NAMES[0]).get_by_text("已停用", exact=True).wait_for()
        self.assertTrue(row(NAMES[2]).get_by_text("已启用", exact=True).is_visible())
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        self.assertFalse([e for e in errors if not e.startswith("Failed to load resource: the server responded with a status of 503")])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
