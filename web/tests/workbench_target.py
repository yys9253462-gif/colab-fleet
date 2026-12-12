"""演练工作台的节点选择、路由变更和后台节点刷新。"""
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


def selected_url(page):
    return parse_qs(urlsplit(page.url).fragment.partition("?")[2]).get("nodeId", [""])[0]


class WorkbenchTargetTest(unittest.TestCase):
    def test_user_selection_wins_after_tab_change(self):
        with simulation(BINARY) as (origin, password, browser, _, _, data):
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                db.executemany("""INSERT INTO pool_nodes(id,name,gpu_type,status,mode,vram_total_gb,
                    created_at,updated_at,last_heartbeat_at)
                    VALUES(?,?,'T4','running','simulation',16,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""",
                               [("switch-a", "甲节点"), ("switch-b", "乙节点")])
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        self.check(ctx.new_page(), origin)
                    finally:
                        ctx.close()

    def test_unavailable_target_cannot_fall_back_to_another_node(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                for state in ("stopped", "removed"):
                    with self.subTest(width=width, state=state):
                        ctx = login(browser, width, origin, password)
                        try:
                            page = ctx.new_page()
                            page.set_default_timeout(8000)
                            initial = True

                            def nodes(route):
                                def node(uid, title, status):
                                    return dict(id=uid, name=title, gpu_type="T4", mode="simulation",
                                                source_type="colab", status=status)
                                rows = [node("other", "其他节点" if initial else "其他节点刷新后", "running")]
                                if initial or state != "removed":
                                    rows.append(node("mine", "指定节点", "running" if initial else "stopped"))
                                route.fulfill(json=dict(items=rows, total=len(rows)))

                            page.route("**/api/pool/nodes", nodes)
                            page.route("**/exec/history?*", lambda r: r.fulfill(json={"items": [], "total": 0}))
                            page.goto(origin + "/#/workbench?nodeId=mine")
                            picker = page.get_by_label("选择目标算力节点")
                            expect(picker).to_have_value("mine")
                            initial = False
                            # 两次刷新也要保持已选节点；不存在时应等用户另选。
                            for _ in range(2):
                                with page.expect_response(lambda r: r.url.endswith("/api/pool/nodes")):
                                    page.get_by_role("button", name="刷新", exact=True).click()
                                expect(picker).to_contain_text("其他节点刷新后")
                            self.assertEqual(selected_url(page), "mine")
                            self.assertNotEqual(picker.input_value(), "other")
                            expect(page.get_by_role("button", name="运行（Ctrl+Enter）")).to_be_disabled()
                            picker.select_option("other")
                            page.wait_for_url(re.compile(r"nodeId=other"))
                            expect(page.get_by_role("button", name="运行（Ctrl+Enter）")).to_be_enabled()
                        finally:
                            ctx.close()

    def test_snippet_fill_and_direct_script_link(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            ctx = login(browser, 1440, origin, password)
            try:
                page = ctx.new_page()
                page.set_default_timeout(8000)
                page.route("**/api/pool/nodes", lambda r: r.fulfill(json=dict(total=1, items=[
                    dict(id="mock", name="演练", gpu_type="T4", mode="simulation", source_type="colab", status="running")])))
                page.route("**/exec/history?*", lambda r: r.fulfill(json={"items": [], "total": 0}))
                page.route("**/api/workbench/mock/files*", lambda r: r.fulfill(json=dict(path="", items=[])))
                page.route("**/api/workbench/snippets", lambda r: r.fulfill(json={"items": [
                    dict(id="one", title="本地小样", command="pwd", category="general",
                         description="测试", created_at="2026-12-11T00:00:00Z")], "total": 1}))
                page.goto(origin + "/#/workbench?nodeId=mock&tab=files")
                page.get_by_role("button", name="填入编辑器", exact=True).first.click()
                editor = page.get_by_placeholder(re.compile("^输入要在目标节点执行"))
                expect(editor).to_be_visible()
                expect(editor).to_have_value("pwd")
                page.wait_for_url(re.compile(r"nodeId=mock$"), timeout=1800)
                page.goto(origin + "/#/workbench?nodeId=mock&tab=files")
                expect(editor).not_to_be_visible()
                page.goto(origin + "/#/workbench?nodeId=mock")
                expect(editor).to_be_visible()
            finally:
                ctx.close()

    def check(self, page, origin):
        page.set_default_timeout(8500)
        errors, requests = [], []
        page.on("pageerror", lambda e: errors.append(type(e).__name__))
        page.on("request", lambda r: requests.append(urlsplit(r.url).path)
                if "/api/workbench/" in r.url else None)
        start = origin + "/#/workbench?nodeId=switch-a"
        picker = page.get_by_label("选择目标算力节点")
        page.goto(start)
        expect(picker).to_have_value("switch-a")
        page.get_by_role("button", name="远程文件管理", exact=True).click()
        page.wait_for_url(re.compile(r"nodeId=switch-a.*tab=files"))
        with page.expect_response(lambda res: "/api/workbench/switch-b/files" in res.url and res.ok):
            picker.select_option("switch-b")
        expect(picker).to_have_value("switch-b")
        after_select = selected_url(page)

        def refresh(route):
            response = route.fetch()
            data = response.json()
            for node in data["items"]:
                node["gpu_util_percent"] = 7
                if node["id"] == "switch-a":
                    node["name"] = "甲节点刷新后"
            route.fulfill(response=response, json=data)

        page.route("**/api/pool/nodes", refresh)
        requests.clear()
        with page.expect_response(lambda res: res.url.endswith("/api/pool/nodes")):
            page.get_by_role("button", name="刷新", exact=True).click()
        expect(picker).to_contain_text("甲节点刷新后")
        self.assertEqual((after_select, selected_url(page), picker.input_value()),
                         ("switch-b", "switch-b", "switch-b"))
        self.assertFalse(any("/switch-a/" in path for path in requests))
        self.assertIn("tab=files", page.url)
        page.reload()
        expect(picker).to_have_value("switch-b")
        page.get_by_role("button", name="脚本执行", exact=True).click()
        page.wait_for_url(re.compile(r"/#/workbench\?nodeId=switch-b$"))
        page.goto(origin + "/#/workbench?nodeId=switch-a&tab=files")
        expect(picker).to_have_value("switch-a")
        self.assertEqual(errors, [])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
