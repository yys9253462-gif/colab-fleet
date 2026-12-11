"""登录锁定列表的本地倒计时与到期复核，仅替换演练 GET 回执。"""

import sys
import unittest
from datetime import datetime, timedelta, timezone

from playwright.sync_api import expect

from browser_simulation import login, simulation


class LockoutCooldownTest(unittest.TestCase):
    def test_visible_cooldowns(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("同时到期", "相同回执手动刷新", "同毫秒换新名单", "后台恢复", "复核失败再重试", "离开页面"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check_case(page, origin, case)
                            finally:
                                page.close()
                finally:
                    context.close()

    def check_case(self, page, origin, case):
        at = datetime.now(timezone.utc).replace(microsecond=0)
        page.clock.install(time=at - timedelta(seconds=1))
        page.clock.pause_at(at)
        reads, writes, errors = [], [], []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
        def row(source, seconds):
            return {"masked_source": source, "failed_attempts": 5 if seconds else 1,
                    "is_locked": bool(seconds), "retry_after_seconds": seconds}

        def serve(route):
            if route.request.method != "GET":
                writes.append(route.request.method)
                route.abort()
                return
            reads.append(1)
            seq = len(reads)
            if case == "复核失败再重试" and seq == 2:
                route.fulfill(status=503, json={"detail": "演练读取暂时中断"})
                return
            if case == "同毫秒换新名单" and seq == 1:
                items = [row("演练来源甲", 30)]
            elif case == "同毫秒换新名单" and seq == 2:
                items = [row("演练来源乙", 2)]
            elif seq == 1 or (case == "相同回执手动刷新" and seq == 2):
                items = [row("演练来源甲", 3), row("演练来源乙", 3)]
            elif case == "同时到期" and seq == 2:
                items = [row("演练来源甲", 0), row("演练来源乙", 2)]
            else:
                items = []
            route.fulfill(json={"window_seconds": 900, "max_attempts": 5, "items": items})

        page.route("**/api/auth/lockouts", serve)
        page.goto(origin + "/#/settings?tab=security")
        panel = page.locator("section").filter(has=page.get_by_role("heading", name="登录防爆破锁定监控"))
        first = panel.get_by_role("row").filter(has_text="演练来源甲")
        expect(first).to_contain_text("30 秒" if case == "同毫秒换新名单" else "3 秒")
        empty = panel.get_by_text("当前统计窗口内未发现失败登录或被锁定来源。", exact=True)
        if case == "同时到期":
            page.clock.fast_forward(1000)
            expect(first).to_contain_text("2 秒", timeout=1100)
            page.clock.fast_forward(2000)
            expect(first).to_contain_text("观察计数中", timeout=1400)
            self.assertEqual(len(reads), 2, "多个同时到期的来源应共用一次查询")
            page.clock.fast_forward(2000)
            expect(empty).to_be_visible(timeout=1400)
            self.assertEqual(len(reads), 3)
        elif case == "相同回执手动刷新":
            page.clock.fast_forward(1000)
            with page.expect_response(lambda r: r.url.endswith("/api/auth/lockouts") and r.ok):
                panel.get_by_role("button", name="刷新", exact=True).click()
            page.clock.fast_forward(2000)
            expect(first).to_contain_text("1 秒", timeout=1100)
            self.assertEqual(len(reads), 2, "手动刷新后仍按旧期限触发复核")
            page.clock.fast_forward(1000)
            expect(empty).to_be_visible(timeout=1400)
        elif case == "同毫秒换新名单":
            before = page.evaluate("Date.now()")
            with page.expect_response(lambda r: r.url.endswith("/api/auth/lockouts") and r.ok):
                panel.get_by_role("button", name="刷新", exact=True).click()
            second = panel.get_by_role("row").filter(has_text="演练来源乙")
            expect(second).to_contain_text("2 秒")
            self.assertEqual(page.evaluate("Date.now()"), before)
            page.clock.fast_forward(2000)
            expect(empty).to_be_visible(timeout=1400)
            self.assertEqual(len(reads), 3)
        elif case == "后台恢复":
            page.evaluate("""() => {
              window.setTestVisible = visible => {
                Object.defineProperty(document, 'hidden', {configurable:true, value:!visible});
                Object.defineProperty(document, 'visibilityState', {configurable:true, value:visible ? 'visible' : 'hidden'});
                document.dispatchEvent(new Event('visibilitychange'));
              };
              window.setTestVisible(false);
            }""")
            page.clock.fast_forward(6000)
            self.assertEqual(len(reads), 1)
            page.evaluate("window.setTestVisible(true)")
            expect(empty).to_be_visible(timeout=1400)
            self.assertEqual(len(reads), 2)
        elif case == "复核失败再重试":
            page.clock.fast_forward(3000)
            retry = panel.get_by_role("button", name="立即重试")
            expect(retry).to_be_visible(timeout=1400)
            expect(first).to_contain_text("待核对")
            page.clock.fast_forward(20_000)
            self.assertEqual(len(reads), 2, "失败后仍在重复自动查询")
            retry.click()
            expect(empty).to_be_visible(timeout=1400)
        elif case == "离开页面":
            page.evaluate("location.hash='/settings?tab=general'")
            expect(panel).to_have_count(0)
        final_reads = len(reads)
        page.clock.fast_forward(60_000)
        self.assertEqual(len(reads), final_reads, "已离开页面或已无锁定记录，仍有定时请求")
        self.assertEqual(writes, [])
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        self.assertFalse([e for e in errors if not e.startswith("Failed to load resource: the server responded with a status of 503")])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
