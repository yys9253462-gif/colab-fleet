"""在本地演练浏览器验证任务状态未知、缓存提示与重试，不下发资源操作。"""

import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import TimeoutError as BrowserTimeout

from browser_simulation import login, simulation


class RacerTaskListErrorTest(unittest.TestCase):
    def test_legacy_queued_task_is_active(self):
        with simulation(BINARY) as (origin, password, browser, _, _, data):
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                db.executemany(
                    """INSERT INTO racer_tasks (id, name, status, mode, created_at)
                       VALUES (?, ?, ?, 'simulation', CURRENT_TIMESTAMP)""",
                    [("queue-1", "旧版排队任务", "queued"), ("past-1", "已结束甲", "failed"),
                     ("past-2", "已结束乙", "cancelled")],
                )
                db.execute("UPDATE racer_tasks SET finished_at=CURRENT_TIMESTAMP WHERE id='past-2'")
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        writes = []

                        def read_only(route):
                            if route.request.method == "GET":
                                route.continue_()
                            else:
                                writes.append(route.request.method)
                                route.abort()

                        page.route("**/api/racer/**", read_only)
                        page.goto(origin + "/#/racer")
                        name = page.get_by_role("button", name="旧版排队任务", exact=True)
                        name.wait_for()
                        row = page.locator("div.group").filter(has=name)
                        state = (row.get_by_text("未中签", exact=True).count(),
                                 row.get_by_role("button", name="重试", exact=True).count(),
                                 row.get_by_title("删除该条历史记录").count(),
                                 row.get_by_role("button", name="停止", exact=True).count())
                        self.assertEqual(state, (0, 0, 0, 1), "排队记录的未中签标签、重试、删除和停止按钮不符")
                        self.assertTrue(row.get_by_text("排队中", exact=True).is_visible())
                        self.assertTrue(page.get_by_title(re.compile("一键清空 2 条已结束")).is_visible())
                        page.get_by_role("button", name="竞速中 (1)", exact=True).click()
                        self.assertTrue(name.is_visible())
                        self.assertFalse(page.get_by_role("button", name="已结束甲", exact=True).is_visible())
                        with page.expect_response(lambda r: "/api/racer/tasks/queue-1/logs" in r.url and r.ok):
                            name.click()
                        self.assertTrue(page.get_by_text(re.compile("^任务排队中")).is_visible())
                        self.assertEqual(writes, [])
                    finally:
                        context.close()

    def test_task_list_failure_and_retry(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for initial in (True, False):
                        with self.subTest(width=width, initial=initial):
                            page = context.new_page()
                            try:
                                self.check_list(page, origin, initial)
                            finally:
                                page.close()
                finally:
                    context.close()

    def check_list(self, page, origin, initial):
        target = re.compile(re.escape(origin + "/api/racer/tasks") + r"(?:\?.*)?$")
        unavailable = initial
        tasks = [dict(id="history-1", name="隔离历史记录", status="cancelled", mode="simulation", finished_at="2026-01-01T00:01:00Z",
                      created_at="2026-01-01T00:00:00Z", gpu_priority=["T4-16GB"], logs=[]),
                 dict(id="active-2", name="隔离运行记录", status="running", mode="simulation",
                      created_at="2026-01-01T01:00:00Z", gpu_priority=["T4-16GB"], logs=[])]
        errors, writes = [], []
        page.on("pageerror", lambda exc: errors.append(str(exc)))
        page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)

        def handle(route):
            req = route.request
            if req.method not in ("GET", "HEAD"):
                writes.append(req.method)
                route.abort()
            elif target.fullmatch(req.url):
                if unavailable:
                    route.fulfill(status=503, json={"detail": "演练任务记录暂时无法读取"})
                else:
                    route.fulfill(json={"items": tasks, "running_count": sum(t["status"] == "running" for t in tasks), "won_count": 0})
            else:
                route.continue_()

        page.route("**/api/racer/**", handle)
        page.goto(origin + "/#/racer")
        alert = page.get_by_role("alert").filter(has_text="演练任务记录暂时无法读取")
        empty = page.get_by_text("暂无抢卡记录", exact=True)
        stop = page.get_by_role("button", name="停止全部", exact=True)
        if initial:
            alert.or_(empty).first.wait_for(timeout=10000)
            self.assertFalse(empty.is_visible(), "列表首次返回 503 却显示暂无抢卡记录")
            self.assertEqual(page.get_by_text("待命", exact=True).count(), 0, "无法读取任务时误报待命")
            self.assertTrue(stop.is_enabled(), "任务数未知时用户无法打开停止确认")
            stop.click()
            dialog = page.get_by_role("dialog")
            self.assertNotIn("0 个", dialog.inner_text())
            dialog.get_by_role("button", name="取消", exact=True).click()
        else:
            history = page.get_by_role("button", name="隔离历史记录", exact=True)
            history.wait_for()
            self.assertTrue(stop.is_enabled())
            with page.expect_response(lambda r: target.fullmatch(r.url) and r.status == 503, timeout=12000):
                unavailable = True  # 等待页面六秒轮询，无需手动刷新或重载。
            try:
                alert.wait_for(timeout=3500)
            except BrowserTimeout:
                self.fail("任务列表后台刷新失败，已有记录上没有读取错误提示")
            self.assertIn("上次", alert.inner_text())
            self.assertTrue(history.is_visible())
            self.assertTrue(page.get_by_role("button", name="隔离运行记录", exact=True).is_visible())
            self.assertEqual(page.get_by_text("待命", exact=True).count(), 0)

        # 初次失败后的恢复拿到两条记录；后台失败后的恢复拿到确实为空的新列表。
        unavailable = False
        if not initial:
            tasks.clear()
        with page.expect_response(lambda r: target.fullmatch(r.url) and r.ok):
            alert.get_by_role("button", name="立即重试", exact=True).click()
        alert.wait_for(state="hidden")
        if initial:
            page.get_by_role("button", name="隔离运行记录", exact=True).wait_for()
            self.assertFalse(empty.is_visible())
            self.assertTrue(stop.is_enabled())
        else:
            empty.wait_for()
            self.assertTrue(stop.is_disabled())
            self.assertGreater(page.get_by_text("待命", exact=True).count(), 0)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        self.assertFalse([msg for msg in errors if not msg.startswith("Failed to load resource: the server responded with a status of 503")])
        self.assertEqual(writes, [])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
