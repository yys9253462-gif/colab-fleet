"""在演练面板核对在线模型探活的单卡反馈、批量结果和重试。"""

import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


MODELS = ("探活甲", "探活乙")


class DeploymentProbeFeedbackTest(unittest.TestCase):
    def test_refresh_feedback(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("单卡断线", "远端探测异常", "部分失败", "全部失败"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check_case(page, origin, case)
                            finally:
                                page.close()
                finally:
                    context.close()

    def check_case(self, page, origin, case):
        states = ["ready", "ready"]
        deps = [dict(id=f"probe-{i}", node_id=f"node-{i}", status="running", mode="simulation",
                     model_name=name, recipe_name=name, node_name=f"显卡{i}", tuning_protocol="openai-chat",
                     created_at="2026-01-01T00:00:00Z", ready_at="2026-01-01T00:01:00Z")
                for i, name in enumerate(MODELS)]
        errors = []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
        page.route(re.compile(re.escape(origin + "/api/recipes/deployments") + r"(?:\?.*)?$"),
                   lambda route: route.fulfill(json={"items": deps, "total": len(deps)}))
        nodes = [dict(id=dep["node_id"], name=dep["node_name"], status="running", mode="simulation",
                      gpu_type="L4", source_type="colab", cu_per_hour=0, keep_alive_count=0,
                      vram_total_gb=24, vram_used_gb=3, gpu_util_percent=12,
                      created_at=dep["created_at"]) for dep in deps]
        page.route("**/api/pool/nodes", lambda route: route.fulfill(json={"items": nodes}))

        def probe(route):
            i = int(route.request.url.split("/")[-2][-1])
            state = states[i]
            if state == "503":
                route.fulfill(status=503, json={"detail": "模型探活接口暂不可用"})
                return
            result = dict(deployment_id=deps[i]["id"], model_name=MODELS[i], ready=state == "ready",
                          mode="simulation", stage=state, checked_at="2026-12-11T00:00:00Z", recent_logs=[])
            if state == "ready":
                result.update(stage_label="已就绪", latency_ms=17, vram_total_gb=24, vram_used_gb=8)
            elif state == "unknown":
                result.update(stage_label="探测异常", hint="远端探针执行超时，请稍后重试。")
            else:
                result.update(stage_label="正在加载显存", hint="权重正在载入。")
            route.fulfill(json=result)

        page.route("**/api/recipes/deployments/*/live-status", probe)
        page.goto(origin + "/#/deployments")
        cards = [page.locator("article").filter(has_text=name) for name in MODELS]
        for card in cards:
            expect(card.get_by_text("实时遥测", exact=True)).to_be_visible()
        toasts = page.get_by_test_id("nexus-toast-stack")

        def click_and_read(button):
            for close in toasts.get_by_role("button", name="关闭通知").all():
                close.click()
            expect(toasts.locator(":scope > div")).to_have_count(0)
            button.click()
            toasts.locator(":scope > div").first.wait_for()
            return toasts.inner_text()

        single = cards[0].get_by_role("button", name="刷新负载", exact=True)
        batch = page.get_by_role("button", name="全量探活", exact=True)
        if case in ("单卡断线", "远端探测异常"):
            states[0] = "503" if case == "单卡断线" else "unknown"
            notice = click_and_read(single)
            reason = "模型探活接口暂不可用" if states[0] == "503" else "远端探针执行超时"
            self.assertIn(reason, notice)
            self.assertEqual(cards[0].get_by_text("实时遥测", exact=True).count(), 0, "失败卡仍把上次数据标为实时遥测")
            self.assertEqual(cards[0].get_by_text("已就绪 · 17ms", exact=True).count(), 0)
            self.assertEqual(cards[0].get_by_text("节点快照", exact=True).count(), 1)
            self.assertIn("探活失败", notice)
            self.assertIn("实时遥测", cards[1].inner_text())
        else:
            states[:] = ["503", "unknown" if case == "全部失败" else "loading"]
            notice = click_and_read(batch)
            counts = "成功 0 个，失败 2 个" if case == "全部失败" else "成功 1 个，失败 1 个"
            self.assertIn(counts, notice)
            self.assertIn(MODELS[0], notice)
            if case == "部分失败":
                self.assertIn("正在加载显存", cards[1].inner_text())

        states[:] = ["ready", "ready"]
        notice = click_and_read(batch)
        self.assertIn("2 个模型探活成功", notice)
        for card in cards:
            self.assertIn("实时遥测", card.inner_text())
            self.assertIn("已就绪 · 17ms", card.inner_text())
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        self.assertFalse([msg for msg in errors if not msg.startswith("Failed to load resource: the server responded with a status of 503")])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
