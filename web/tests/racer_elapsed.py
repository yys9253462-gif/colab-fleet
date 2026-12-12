"""只读演练任务，核对胜出总耗时、任务切换和刷新，不发起任何抢卡。"""

import re
import sys
import unittest
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


START = "2026-12-12T10:00:00Z"
END = "2026-12-12T18:06:33+08:00"
ELAPSED = re.compile(r"总耗时\s*6\s*分\s*33\s*秒")


def task(name, status, end=None):
    row = dict(id="elapsed-" + name, name=name, status=status, mode="simulation",
               created_at=START, gpu_priority=["T4-16GB"], account_ids=[], region_codes=[], logs=[])
    if end is not None:
        row["finished_at"] = end
    if status == "succeeded":
        row.update(winner_gpu_type="T4-16GB", winner_vram_gb=16, winner_node_id="demo-node")
    return row


class RacerElapsedTest(unittest.TestCase):
    def test_winner_elapsed_in_list_and_history(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        self.check(ctx.new_page(), origin, width)
                    finally:
                        ctx.close()

    def check(self, page, origin, width):
        tasks = [task("演练竞速中", "running"), task("演练胜出", "succeeded", END),
                 task("演练未中签", "failed", END), task("时间逆序", "succeeded", "2026-12-12T09:59:59Z"),
                 task("缺少结束时间", "succeeded"), task("无效时间", "succeeded", "invalid")]
        writes, errors = [], []

        def dispatch(route):
            req = route.request
            path = urlsplit(req.url).path
            if not req.url.startswith(origin + "/"):
                route.abort()
            elif path.startswith("/api/racer/") and req.method != "GET":
                writes.append(path)
                route.abort()
            elif path == "/api/racer/tasks":
                running = sum(row["status"] == "running" for row in tasks)
                route.fulfill(json={"items": tasks, "total": len(tasks), "running_count": running,
                                    "won_count": sum(row["status"] == "succeeded" for row in tasks)})
            elif path.startswith("/api/racer/tasks/") and path.endswith("/logs"):
                route.fulfill(json={"logs": []})
            else:
                route.continue_()

        page.route("**/*", dispatch)
        page.on("pageerror", lambda _: errors.append(True))
        page.clock.install()
        page.goto(origin + "/#/racer")
        history = page.locator("section").filter(has=page.get_by_role("heading", name="近期竞速任务", exact=True))
        terminal = page.locator("div").filter(has=page.get_by_label("过滤日志", exact=True)).filter(
            has=page.get_by_role("button", name="查看全部日志", exact=True)).last

        def select(name):
            button = history.get_by_role("button", name=name, exact=True)
            button.click()
            expect(terminal).to_contain_text("任务日志 · " + name)
            return history.locator("div.group").filter(has=page.get_by_role("button", name=name, exact=True))

        for refresh in (False, True):
            if refresh:
                page.reload()
            winner = select("演练胜出")
            expect(winner).to_contain_text("抢卡胜出")
            print(f"宽度 {width}，刷新 {refresh}，列表总耗时 {bool(ELAPSED.search(winner.inner_text()))}，"
                  f"日志总耗时 {bool(ELAPSED.search(terminal.inner_text()))}，预期 6 分 33 秒", flush=True)
            for label, area in (("近期竞速任务", winner), ("选中任务日志", terminal)):
                with self.subTest(refresh=refresh, area=label):
                    self.assertTrue(ELAPSED.search(area.inner_text()), f"{label}未显示总耗时 6 分 33 秒")
            self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
        for row in tasks:
            if row["name"] == "演练胜出":
                continue
            with self.subTest(task=row["name"]):
                card = select(row["name"])
                for area in (card, terminal):
                    self.assertNotRegex(area.inner_text(), r"总耗时\s*\d|NaN|Infinity")
                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
        # 保持当前选择，等列表轮询拿到胜出记录，不能套用另一条历史任务的耗时。
        active = select("演练竞速中")
        expect(terminal).to_contain_text("已持续")
        completed = task("演练竞速中", "succeeded", "2026-12-12T10:00:47Z")
        completed["logs"] = [dict(task_id=completed["id"], type="winner_locked", seq=1, attempt=2,
                                  message="演练锁定显卡", timestamp=completed["finished_at"])]
        tasks[0] = completed
        page.clock.fast_forward(7000)
        expect(active).to_contain_text("总耗时 47 秒")
        expect(terminal).to_contain_text("总耗时 47 秒")
        expect(terminal).not_to_contain_text("已持续")
        page.clock.fast_forward(60000)
        expect(terminal).to_contain_text("总耗时 47 秒")
        terminal.get_by_role("button", name="查看全部日志", exact=True).click()
        expect(page.get_by_text("演练锁定显卡 · 总耗时 47 秒", exact=True)).to_be_visible()
        self.assertEqual(writes, [])
        self.assertEqual(errors, [])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
