"""用合成设备列表和浏览器时钟验证自然到期，不提交吊销请求。"""

import re
import sys
import unittest
from datetime import datetime, timedelta, timezone
from email.utils import format_datetime

from browser_simulation import login, simulation


class SessionNaturalExpiryTest(unittest.TestCase):
    def test_device_expires_while_page_is_open(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("列表", "单设备确认", "全部确认", "刷新替换期限", "本机快一小时", "本机慢一小时"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check_expiry(page, origin, case)
                            finally:
                                page.close()
                finally:
                    context.close()

    def check_expiry(self, page, origin, case):
        start = datetime.now(timezone.utc).replace(microsecond=0)
        client = start + timedelta(hours={"本机快一小时": 1, "本机慢一小时": -1}.get(case, 0))
        page.clock.install(time=client - timedelta(seconds=2))
        page.clock.pause_at(client)

        def iso(seconds):
            return (start + timedelta(seconds=seconds)).isoformat()

        current = dict(token_prefix="样本本机", is_current=True, created_at=iso(-3600), expires_at=iso(7260))
        peer = dict(token_prefix="样本短期", is_current=False, created_at=iso(-300), expires_at=iso(5))
        items = [current, peer]
        if case == "刷新替换期限":
            items.append(dict(token_prefix="样本旧格式", is_current=False, created_at=iso(-300), expires_at="未知旧格式"))
        reads, writes, errors = [], [], []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)

        def serve(route):
            if route.request.method == "GET":
                reads.append(1)
                headers = {"Date": format_datetime(start, usegmt=True)} if client != start else {}
                route.fulfill(json={"items": items, "total": len(items)}, headers=headers)
            else:
                writes.append(route.request.method)
                route.abort()

        page.route("**/api/auth/sessions**", serve)
        page.goto(origin + "/#/settings?tab=security")
        panel = page.locator("section").filter(has=page.get_by_role("heading", name="活跃管理会话"))
        short = panel.get_by_text("样本短期", exact=True).filter(visible=True)
        short.wait_for()
        revoke = panel.get_by_role("button", name="吊销此设备", exact=True)
        others = panel.get_by_role("button", name=re.compile("踢出其余设备"))
        self.assertTrue(panel.get_by_text(f"{len(items)} 台设备", exact=True).is_visible())
        if case == "单设备确认":
            revoke.click()
        elif case == "全部确认":
            others.click()
        elif case == "刷新替换期限":
            self.assertTrue(panel.get_by_text("未知", exact=True).filter(visible=True).is_visible())
            peer["expires_at"] = iso(8)
            with page.expect_response(lambda r: r.url.endswith("/api/auth/sessions") and r.ok):
                panel.get_by_role("button", name="刷新", exact=True).click()
            page.clock.fast_forward(5_000)
            self.assertTrue(short.is_visible(), "刷新提供的新期限未生效")
        dialog = page.get_by_role("dialog")
        if case in ("单设备确认", "全部确认"):
            dialog.wait_for()
        initial_reads = len(reads)
        page.clock.fast_forward(2_999 if case == "刷新替换期限" else 4_999)
        self.assertTrue(short.is_visible(), "设备尚未到期就被移除")
        page.clock.fast_forward(1)
        if case in ("单设备确认", "全部确认"):
            # 动画退场后也不应留下可操作的确认框。
            page.clock.run_for(350)
            self.assertFalse(dialog.is_visible(), "设备到期后仍可在确认弹窗提交吊销")
        self.assertFalse(short.is_visible(), "设备过期后仍留在活跃列表并提供吊销")
        remaining = len(items) - 1
        self.assertTrue(panel.get_by_text(f"{remaining} 台设备", exact=True).is_visible())
        self.assertEqual(revoke.count(), remaining - 1)
        self.assertEqual(others.is_disabled(), remaining == 1)
        self.assertIn(f"（{remaining - 1}）", others.inner_text())
        self.assertTrue(panel.get_by_text("当前本机", exact=True).filter(visible=True).is_visible())
        if case == "刷新替换期限":
            self.assertTrue(panel.get_by_text("未知", exact=True).filter(visible=True).is_visible())
        # 远期设备的分钟倒计时也要继续走，且不需要重新拉取会话列表。
        page.clock.fast_forward(60_000)
        self.assertTrue(panel.get_by_text("剩 1 小时 59 分", exact=True).filter(visible=True).is_visible())
        self.assertEqual(len(reads), initial_reads)
        self.assertEqual(writes, [])
        self.assertFalse(errors, errors)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
