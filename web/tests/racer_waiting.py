"""验证等待、隔离和原任务续跑，只允许发送到回环测试服务的只读请求。"""
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation
from racer_concurrency import racing_task
from racer_layout import fixture, sample


class RaceWaitingTest(unittest.TestCase):
    def test_race_waiting_and_recovery(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                for state in ("waiting", "isolation", "suspended"):
                    with self.subTest(width=width, state=state):
                        ctx = login(browser, width, origin, password)
                        try:
                            self.exercise(ctx.new_page(), origin, state)
                        finally:
                            ctx.close()

    def exercise(self, page, origin, state):
        page.set_default_timeout(5000)
        page.add_init_script("""
        window.EventSource = class extends EventTarget {
            constructor() {
                super();
                window.notifyRace = ev => this.dispatchEvent(new MessageEvent('racer', {data: JSON.stringify(ev)}));
                setTimeout(() => this.onopen?.(), 0);
            }
            close() {}
        }
        """)
        views = sample()
        task = racing_task("waiting-one", "自动续跑任务", ["US"], max_attempts=0, until_success=True)

        def entry(sequence, kind, reason, account=None):
            return dict(type=kind, task_id=task["id"], timestamp=task["created_at"],
                        message=reason, mode="simulation", event_source="fixture", seq=sequence, account_id=account)

        task["logs"] = [entry(1, "task_started", "最初一轮已派发")]
        if state == "waiting":
            task["logs"].append(entry(2, "round_waiting", "等待可用账号，所有账号仍在冷却"))
        elif state == "isolation":
            task["logs"].extend([
                entry(2, "release_unconfirmed", "正在确认分配", "acct1"),
                entry(3, "account_isolated", "申请回执未返回，已暂停该账号", "acct1"),
                entry(4, "probe", "其余账号正常申请"),
            ])
        else:
            task.update(status="queued")
            task["logs"].append(entry(2, "task_suspended", "升级后自动续跑"))
        views["/api/racer/tasks"] = dict(items=[task], running_count=1, total=1)
        views["/api/racer/tasks/waiting-one/logs"] = dict(logs=task["logs"], truncated=False)
        issues = fixture(page, origin, views)
        page.goto(origin + "/#/racer")
        row = page.locator(".task-row").filter(has_text="自动续跑任务")
        row.wait_for()
        active = page.locator(".active-race")
        progress = page.locator(".terminal-progress")
        expect(row.get_by_role("button", name="重试", exact=True)).to_have_count(0)
        expect(row.get_by_role("button", name="停止", exact=True)).to_be_visible()
        expect(row).not_to_contain_text("未中签")

        def push(*events):
            task["logs"].extend(events)
            page.evaluate("events => events.forEach(e => notifyRace(e))", list(events))

        if state == "waiting":
            expect(row).to_contain_text("等待可用账号", timeout=1700)
            expect(row).to_contain_text("所有账号仍在冷却")
            expect(active).to_contain_text("等待可用账号")
            expect(progress).to_contain_text("等待可用账号")
            push(entry(3, "round_waiting", "等待可用代理，地区出口暂时熔断"))
            expect(row).to_contain_text("地区出口暂时熔断", timeout=1800)
            expect(progress).to_contain_text("等待可用代理")
            push(entry(4, "round_waiting", "等待核对，正在复查实例"))
            expect(row).to_contain_text("等待核对")
            push(entry(5, "probe", "恢复派发"))
            expect(row).not_to_contain_text("等待核对")
            expect(active).to_contain_text("竞速中")
        elif state == "isolation":
            expect(row).to_contain_text("等待核对", timeout=1700)
            expect(row).to_contain_text("申请回执未返回")
            expect(row).to_contain_text("竞速中")
            expect(row).not_to_contain_text("核对后再重试")
            push(entry(5, "account_resumed", "已确认原账号未分配", "acct1"))
            expect(row).not_to_contain_text("等待核对", timeout=1800)
            expect(row).not_to_contain_text("核对后再重试")
        else:
            expect(row).to_contain_text("挂起", timeout=1700)
            expect(row).to_contain_text("升级后自动续跑")
            task.update(status="running")
            push(entry(3, "task_resumed", "任务已在原记录续跑"), entry(4, "probe", "恢复派发"))
            expect(row).to_contain_text("续跑", timeout=1800)
            expect(row).not_to_contain_text("升级后自动续跑")
            row.get_by_role("button", name="自动续跑任务", exact=True).click()
            expect(page.locator(".terminal-viewport")).to_contain_text("最初一轮已派发")
            expect(page.locator(".terminal-viewport")).to_contain_text("任务已在原记录续跑")
        self.assertLessEqual(page.evaluate("document.documentElement.scrollWidth"), page.viewport_size["width"] + 1)
        self.assertFalse(issues)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
