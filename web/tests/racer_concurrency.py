"""抢卡并发读数隔离验收，使用合成任务，不提交抢卡请求。"""

import sys
import unittest
from datetime import datetime, timezone

from playwright.sync_api import expect

from browser_simulation import login, simulation
from racer_layout import fixture, sample


def racing_task(key, label, regions, **extra):
    return dict(id=key, name=label, status="running", mode="simulation",
                gpu_priority=["G4-Blackwell-96GB"], account_ids=["acct1"],
                region_codes=regions, multi_region_enabled=bool(regions),
                region_probe_concurrency=6, include_direct_region=True, logs=[],
                created_at=datetime.now(timezone.utc).isoformat(), **extra)


class RacerConcurrencyTest(unittest.TestCase):
    def test_requests_not_regions(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        self.check(context.new_page(), origin)
                    finally:
                        context.close()

    def check(self, page, origin):
        views = sample()
        first = racing_task("first", "五区任务", ["US", "KR", "JP", "SE", "SG"],
                            in_flight=2, peak_concurrency=4, concurrency_seq=20)
        views["/api/racer/tasks"] = dict(items=[first], total=1, running_count=1, won_count=0)
        issues = fixture(page, origin, views)
        page.goto(origin + "/#/racer")
        for selector in (".terminal-progress", ".active-race", ".race-overview .activity"):
            area = page.locator(selector)
            expect(area).to_be_visible()
            expect(area).not_to_contain_text("5 区域并发", timeout=1000)
            expect(area).to_contain_text("当前并发 2 路")
            expect(area).to_contain_text("峰值 4 路")
            expect(area).to_contain_text("5 个区域")
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
        self.assertFalse(issues)

    def test_stream_replay_and_reconnect(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        self.stream(context.new_page(), origin)
                    finally:
                        context.close()

    def stream(self, page, origin):
        # 合成 SSE，控制实时、乱序、重连回放的顺序。所有业务写请求仍由 fixture 拦截。
        page.add_init_script("""
            window.EventSource = class extends EventTarget {
                constructor() {
                    super();
                    window.testStream = this;
                    queueMicrotask(() => {
                        this.onopen?.();
                        this.dispatchEvent(new MessageEvent("ready", {data: "{}"}));
                        document.documentElement.dataset.racerReady = "yes";
                    });
                }
                close() {}
            };
        """)
        views = sample()
        first = racing_task("first", "五区任务", ["US", "KR", "JP", "SE", "SG"],
                            in_flight=1, concurrency_seq=10)
        second = racing_task("second", "双区任务", ["KR", "JP"], peak_concurrency=3, concurrency_seq=6)
        past = racing_task("past", "已结束任务", ["US"], peak_concurrency=2)
        past["status"] = "stopped"
        views["/api/racer/tasks"] = dict(items=[first, second, past], total=3, running_count=2, won_count=0)
        history = []
        views["/api/racer/tasks/second/logs"] = dict(logs=history)
        views["/api/racer/tasks/first/logs"] = dict(logs=[])
        issues = fixture(page, origin, views)
        page.goto(origin + "/#/racer")
        footer = page.locator(".terminal-progress")
        info = page.locator(".race-overview .activity")
        log = page.locator(".terminal-viewport")
        area = page.locator(".active-race")
        expect(page.locator("html")).to_have_attribute("data-racer-ready", "yes")

        def push(key, seq, **values):
            entry = {"type": "concurrency", "task_id": key, "seq": seq, **values}
            page.evaluate("""entry => window.testStream.dispatchEvent(
                new MessageEvent("racer", {data: JSON.stringify(entry)}))""", entry)

        def check(task, current, peak):
            for panel in (footer, info, area):
                expect(panel).to_contain_text(task)
                expect(panel).to_contain_text(f"当前并发 {current} 路" if current is not None else "当前并发待更新")
                if peak is None:
                    expect(panel).not_to_contain_text("峰值")
                else:
                    expect(panel).to_contain_text(f"峰值 {peak} 路")

        check("五区任务", 1, None)
        push("first", 12, in_flight=3, peak_concurrency=3, message="内部状态不应出现在终端")
        push("first", 11, in_flight=5, peak_concurrency=5)
        check("五区任务", 3, 3)
        push("first", 13, in_flight=0)
        check("五区任务", 0, 3)
        expect(log).not_to_contain_text("内部状态")
        page.get_by_role("button", name="双区任务", exact=True).click()
        check("双区任务", None, 3)
        push("first", 14, in_flight=2)
        push("second", 7, in_flight=1, message="普通事件携带在途数", type="probe")
        expect(log).to_contain_text("普通事件携带在途数")
        check("双区任务", 1, 3)
        history.extend([
            dict(type="concurrency", task_id="second", seq=6, in_flight=3, message="内部状态回放"),
            dict(type="concurrency", task_id="second", seq=8, in_flight=0, message="内部状态回放"),
            dict(type="concurrency", task_id="first", seq=99, in_flight=6, message="无关任务回放"),
        ])
        with page.expect_response(origin + "/api/racer/tasks/second/logs"):
            page.get_by_role("button", name="重连", exact=True).click()
        check("双区任务", 0, 3)
        expect(log).not_to_contain_text("内部状态回放")
        second.update(in_flight=2, concurrency_seq=9)
        with page.expect_response("**/api/racer/tasks?*"):
            page.get_by_role("button", name="重连", exact=True).click()
        check("双区任务", 2, 3)
        page.get_by_role("button", name="已结束任务", exact=True).click()
        expect(footer).not_to_be_attached()
        expect(area).not_to_be_attached()
        expect(info).not_to_contain_text("当前并发")
        page.get_by_role("button", name="查看全部日志", exact=True).click()
        check("五区任务", 2, 3)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
        self.assertFalse(issues)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
