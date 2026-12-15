"""只在隔离演练页面拦截请求，验证真实组件对重连、撤销和停止操作的反应。"""
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation
from racer_concurrency import racing_task
from racer_layout import fixture, sample


class RacerStreamState(unittest.TestCase):
    def test_racer_stream_state(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for check in ("draining", "replaced", "mode", "gap", "revoked", "truncated", "stop"):
                with self.subTest(check=check):
                    ctx = login(browser, 1440, origin, password)
                    try:
                        self.exercise(ctx.new_page(), origin, check, password)
                    finally:
                        ctx.close()

    def exercise(self, page, origin, check, password):
        page.set_default_timeout(4500)
        page.add_init_script("""
        window.raceStreams = [];
        window.EventSource = class extends EventTarget {
          constructor(raw) {
            super();
            const params = new URL(raw, location.href).searchParams;
            this.mode = params.get('mode');
            this.replay = params.get('replay');
            window.raceStreams.push(this);
            document.documentElement.dataset.raceStreams = window.raceStreams.length;
            setTimeout(() => { this.onopen?.(); this.send('ready', {}); }, 0);
          }
          close() { this.closed = true; }
          send(name, data) { this.dispatchEvent(new MessageEvent(name,{data: JSON.stringify(data)})); }
        };
        """)
        views = sample()
        task = racing_task("check", "回执检查", ["JP"])
        msg = dict(task_id="check", seq=2**48, type="probe", message="补拉到的旧记录", timestamp=task["created_at"])
        path = "/api/racer/tasks/check/logs"
        views[path] = dict(logs=[], truncated=False)
        if check == "draining":
            task.update(status="cancelled", finished_at=None)
            views[path] = dict(logs=[msg], truncated=False)
        if check == "truncated":
            warnings = [dict(msg, type="release_unconfirmed", account_id="acct1", message="代理连接中断，未收到分配回执")]
            task.update(status="failed", logs=warnings, truncated=False)
        views["/api/racer/tasks"] = dict(items=[task], running_count=int(task["status"]=="running" or check=="draining"), total=1)
        issues = fixture(page, origin, views)
        stops = []
        page.route("**/api/racer/stop", lambda route: stops.append(route))
        page.goto(origin + "/#/racer")
        row = page.get_by_role("button", name="回执检查", exact=True)
        row.wait_for()
        expect(page.locator("html")).to_have_attribute("data-race-streams", "1")
        if check == "draining":
            expect(page.locator(".race-history")).to_contain_text("收尾中", timeout=1700)
            expect(page.locator(".active-race")).to_contain_text("收尾中")
            expect(page.locator(".race-config-header")).to_contain_text("收尾中", timeout=1500)
            expect(page.locator(".terminal-progress")).to_contain_text("收尾中")
            expect(page.locator(".task-actions button")).to_have_count(0)
            expect(page.get_by_role("button", name="停止全部")).to_be_disabled()
            with page.expect_response(lambda r: r.url.endswith(path)):
                row.click()
            expect(page.locator(".terminal-viewport")).to_contain_text(msg["message"])
            task.update(finished_at=task["created_at"])
            views["/api/racer/tasks"]["running_count"] = 0
            page.get_by_role("button", name="全局刷新", exact=True).click()
            expect(page.locator(".race-history")).to_contain_text("已停止")
            expect(page.locator(".terminal-progress")).to_have_count(0)
        elif check == "replaced":
            # 在同一个隔离服务登录新会话，让上一条流的撤销晚到。
            page.route(origin + "/api/auth/login", lambda route: route.continue_())
            page.evaluate("""async password => {
                const response = await fetch('/api/auth/login', {
                    method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({password})
                });
                const login = await response.json();
                if (!response.ok || !login.access_token) throw Error('新会话未建立');
                localStorage.setItem('nexus_v2_admin_token', login.access_token);
                raceStreams[0].send('session_revoked', {});
            }""", password)
            expect(page.locator("html")).to_have_attribute("data-race-streams", "2", timeout=2200)
            self.assertTrue(page.evaluate("raceStreams[0].closed && !raceStreams[1].closed"))
            page.evaluate("raceStreams[1].send('racer',{message:'新会话回执',type:'probe'})")
            expect(page.locator(".terminal-viewport")).to_contain_text("新会话回执")
            page.evaluate("raceStreams[1].send('session_revoked', {})")
            page.wait_for_url("**/#/login**", timeout=2200)
        elif check == "mode":
            page.evaluate("raceStreams[0].send('racer', {message:'旧模式独有日志',type:'probe'})")
            expect(page.locator(".terminal-viewport")).to_contain_text("旧模式独有日志")
            views["/api/accounts"]["mode"] = "live"
            # 账号先刷新到真实模式时，任务列表可能还返回切换前的缓存。
            views["/api/racer/tasks"] = dict(items=[task], running_count=1, total=1)
            page.get_by_role("button", name="全局刷新", exact=True).click()
            expect(page.locator("html")).to_have_attribute("data-race-streams", "2", timeout=3000)
            self.assertEqual(page.evaluate("raceStreams.map(s => [s.mode,!!s.closed])"),
                             [["simulation", True], ["live", False]])
            expect(page.locator(".terminal-viewport")).not_to_contain_text("旧模式独有日志")
            expect(row).not_to_be_attached()
        elif check == "gap":
            with page.expect_response(lambda r: r.url.endswith(path)):
                row.click()
            views[path] = dict(logs=[msg], truncated=False)
            page.evaluate("raceStreams.at(-1).send('gap', {resync_required:true})")
            expect(page.locator(".terminal-viewport")).to_contain_text(msg["message"], timeout=2200)
            self.assertEqual(page.evaluate("raceStreams.at(-1).replay"), "120")
        elif check == "revoked":
            page.evaluate("raceStreams.at(-1).send('session_revoked', {})")
            page.wait_for_url("**/#/login**", timeout=2200)
            self.assertTrue(page.evaluate("raceStreams.at(-1).closed"))
        elif check == "truncated":
            notice = page.locator(".recheck-notice")
            expect(notice.get_by_role("link")).to_have_attribute("href", "#/gpu-pool?account=acct1", timeout=1500)
            expect(notice).to_contain_text("代理中断，未确认是否开卡")
        else:
            first = page.get_by_role("button", name="立即停止", exact=True)
            second = page.locator(".task-actions").get_by_role("button", name="停止", exact=True)
            with page.expect_request("**/api/racer/stop"):
                first.click()
            try:
                self.assertEqual([first.is_disabled(), second.is_disabled()], [True, True])
                second.evaluate("b=>b.click()")
                self.assertEqual(len(stops), 1)
            finally:
                for request in stops:
                    request.fulfill(json=dict(ok=True, stopped_count=1))
        self.assertFalse(issues)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
