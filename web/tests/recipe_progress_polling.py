"""演练配方下发结果的探活定时、临时失败恢复及关闭时的清理。"""

import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import TimeoutError as BrowserTimeout

from browser_simulation import login, simulation


class RecipeProgressPollingTest(unittest.TestCase):
    def test_progress_resumes_after_refresh(self):
        for width in (1440, 390):
            for case in ("手动跨周期", "手动503", "自动503", "关闭弹窗"):
                with self.subTest(width=width, case=case), simulation(BINARY) as (origin, password, browser, _, _, data):
                    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                        db.execute("""INSERT INTO pool_nodes(id,name,gpu_type,vram_total_gb,disk_total_gb,
                                      mode,last_heartbeat_at,created_at,updated_at)
                                      VALUES('progress','演练显卡','G4-96GB',96,500,
                                      'simulation',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""")
                    context = login(browser, width, origin, password)
                    try:
                        self.check(context.new_page(), origin, case)
                    finally:
                        context.close()

    def check(self, page, origin, case):
        reads, errors = [], []
        page.set_default_timeout(5500)
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)

        def probe(route):
            dep = route.request.url.split("/")[-2]
            reads.append(dep)
            if len(reads) == 2 and "503" in case:
                route.fulfill(status=503, json={"detail": "演练进度读取暂时中断"})
            else:
                ready = len(reads) >= 3
                route.fulfill(json={"deployment_id": dep, "mode": "simulation", "ready": ready,
                                    "stage": "ready" if ready else "loading", "process_alive": True,
                                    "stage_label": "演练模型已就绪" if ready else f"演练加载进度{len(reads)}",
                                    "latency_ms": 7, "recent_logs": []})

        page.route("**/api/recipes/deployments/*/live-status", probe)
        page.clock.install()
        page.goto(origin + "/#/recipes?search=gpt-oss-120b")
        page.get_by_role("button", name="一键部署", exact=True).click()
        panel = page.get_by_role("dialog")
        # 延迟第二条完整回执的交付，既能跨过计划中的轮询，也能在离页后释放。
        page.evaluate("""() => {
          const native = Response.prototype.text;
          let probes = 0;
          Response.prototype.text = async function() {
            const text = await native.call(this);
            if (this.url.endsWith('/live-status') && ++probes === 2) {
              await new Promise(resolve => {
                window.releaseProbe = resolve;
                document.documentElement.dataset.heldProbe = 'yes';
              });
            }
            return text;
          };
        }""")
        with page.expect_response(lambda r: r.request.method == "POST" and r.url.endswith("/api/recipes/deploy") and r.ok):
            panel.get_by_role("button", name="确认一键部署", exact=True).click()
        panel.get_by_text("演练加载进度1", exact=True).wait_for()
        refresh = panel.get_by_role("button", name="刷新进度", exact=True)
        if case == "自动503":
            page.clock.fast_forward(5000)
        else:
            refresh.click()
        page.locator('html[data-held-probe="yes"]').wait_for(state="attached")
        page.clock.fast_forward(6000)
        self.assertEqual(len(reads), 2, "上一条探活尚未返回就出现重叠请求")
        self.assertTrue(refresh.is_disabled())
        if case == "关闭弹窗":
            panel.get_by_role("button", name="关闭弹窗", exact=True).click()
            panel.wait_for(state="hidden")
        page.evaluate("""async () => {
          releaseProbe();
          await new Promise(ok => requestAnimationFrame(() => requestAnimationFrame(ok)));
        }""")
        if case == "关闭弹窗":
            page.clock.fast_forward(20_000)
            self.assertEqual(len(reads), 2, "关闭后仍然继续探活")
        else:
            if "503" in case:
                self.assertTrue(panel.get_by_role("alert").filter(has_text="演练进度读取暂时中断").is_visible(),
                                "进度读取返回 503，弹窗没有错误提示")
                self.assertTrue(panel.get_by_text("演练加载进度1", exact=True).is_visible(), "上一条有效进度丢失")
            else:
                panel.get_by_text("演练加载进度2", exact=True).wait_for()
            if "503" in case:
                # 首个失败后退避到 9 秒，先验证不会按正常的 4.5 秒周期再次发请求。
                page.clock.fast_forward(5000)
                page.evaluate("new Promise(ok => requestAnimationFrame(() => requestAnimationFrame(ok)))")
                self.assertEqual(len(reads), 2, "503 后未延长探活间隔")
                self.assertTrue(refresh.is_enabled(), "退避期间应允许用户主动刷新")
            with page.expect_response(lambda r: r.url.endswith("/live-status") and r.ok):
                page.clock.fast_forward(5000)
            try:
                panel.get_by_text("已就绪", exact=True).wait_for(timeout=1200)
            except BrowserTimeout:
                self.fail(f"未自动恢复到就绪，实际发出 {len(reads)} 次探活请求")
            self.assertEqual(len(reads), 3)
            self.assertEqual(len(set(reads)), 1)
            self.assertFalse(panel.get_by_role("alert").is_visible())
            page.clock.fast_forward(20_000)
            self.assertEqual(len(reads), 3, "就绪后仍然轮询")
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
        self.assertFalse([e for e in errors if not e.startswith("Failed to load resource: the server responded with a status of 503")])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
