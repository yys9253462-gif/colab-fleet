"""在隔离显卡池验证心跳回执、令牌刷新说明与批量反馈。"""

import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


class PoolHeartbeatReceiptsTest(unittest.TestCase):
    def test_heartbeat_feedback(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            pool = api.get("/api/pool/nodes", headers=headers).json()
            pool["items"] = [
                dict(id=f"node-{i}", name=name, source_type="ssh" if i == 1 else "colab",
                     status="running", mode="simulation", gpu_type="T4-16GB", cu_per_hour=1,
                     vram_used_gb=2, vram_total_gb=16, idle_seconds=0, keep_alive_count=1,
                     created_at="2026-01-01T00:00:00Z")
                for i, name in enumerate(("演练云卡甲", "演练自有主机", "演练云卡乙", "演练云卡丙"))]
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("云端探测失败", "云端令牌", "自有主机", "混合批次"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check_case(page, origin, pool, case)
                            finally:
                                page.close()
                finally:
                    context.close()

    def check_case(self, page, origin, pool, case):
        errors, hits = [], []
        states = ["ok"] * len(pool["items"])
        page.on("pageerror", lambda exc: errors.append(str(exc)))
        page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
        page.route(origin + "/api/pool/nodes", lambda route: route.fulfill(json=pool))

        def respond(route):
            i = int(route.request.url.split("/")[-2].removeprefix("node-"))
            hits.append(i)
            state = states[i]
            if state == "503":
                route.fulfill(status=503, json={"detail": "演练探针暂不可达"})
                return
            ok = state in ("ok", "refreshed")
            message = {"timeout": "本次心跳探测失败：演练探针超时", "gone": "云端会话已终止回收"}.get(state, "心跳探测成功")
            route.fulfill(json={"node_id": f"node-{i}", "ok": ok, "alive": state != "gone",
                                "session_gone": state == "gone", "token_refreshed": state == "refreshed",
                                "message": message, "error_message": "" if ok else message})

        page.route("**/api/pool/nodes/*/heartbeat", respond)
        page.goto(origin + "/#/gpu-pool")
        toasts = page.get_by_test_id("nexus-toast-stack")

        def click(button):
            for close in toasts.get_by_role("button", name="关闭通知").all():
                close.click()
            expect(toasts.locator(":scope > div")).to_have_count(0)
            button.click()
            toast = toasts.locator(":scope > div").first
            toast.wait_for()
            return toast

        def node_button(i):
            node = pool["items"][i]
            card = page.locator(".nexus-card-hover").filter(has=page.get_by_text(node["name"], exact=True))
            return card.get_by_role("button", name="探活自检" if i == 1 else "立即心跳", exact=True)

        if case == "云端探测失败":
            states[0] = "timeout"
            toast = click(node_button(0))
            self.assertEqual(toast.locator(".text-rose-500").count(), 1, "业务失败回执误报正常")
            self.assertIn("演练探针超时", toast.inner_text())
            self.assertNotIn("已刷新", toast.inner_text())
            states[0] = "ok"
            toast = click(node_button(0))
            self.assertEqual(toast.locator(".text-emerald-500").count(), 1)
            self.assertEqual(hits, [0, 0])
        elif case in ("云端令牌", "自有主机"):
            i = 0 if case == "云端令牌" else 1
            toast = click(node_button(i))
            self.assertNotIn("已刷新", toast.inner_text(), "回执没有确认令牌或遥测更新")
            self.assertEqual(toast.locator(".text-emerald-500").count(), 1)
            if i == 0:
                states[i] = "refreshed"
                toast = click(node_button(i))
                self.assertIn("已刷新", toast.inner_text())
                self.assertIn("令牌", toast.inner_text())
            self.assertEqual(hits, [0, 0] if i == 0 else [1])
        else:
            states[:] = ["timeout", "ok", "gone", "503"]
            batch = page.get_by_role("button", name=re.compile("全部在线卡一键心跳"))
            toast = click(batch)
            self.assertIn("成功 1 台", toast.inner_text())
            self.assertIn("会话已回收 1 台", toast.inner_text())
            self.assertIn("失败 2 台", toast.inner_text())
            self.assertEqual(toast.locator(".text-emerald-500").count(), 0)
            states[:] = ["ok"] * 4
            toast = click(batch)
            self.assertIn("成功 4 台", toast.inner_text())
            self.assertIn("失败 0 台", toast.inner_text())
            self.assertEqual(toast.locator(".text-emerald-500").count(), 1)
            self.assertEqual(sorted(hits), [0, 0, 1, 1, 2, 2, 3, 3])
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        self.assertFalse([e for e in errors if not e.startswith("Failed to load resource: the server responded with a status of 503")])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
