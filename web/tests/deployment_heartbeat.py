"""验证在线模型卡的探测、启动计时与心跳回执。运行时传入内嵌前端的二进制路径。"""

import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


class DeploymentHeartbeatBrowserTest(unittest.TestCase):
    def test_unknown_probe_and_heartbeat_receipts(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        self.check_card(context, origin)
                    finally:
                        context.close()

    def check_card(self, context, origin):
        page = context.new_page()
        warning = "官方 Colab CLI 未返回可核对的结果"
        deployment = dict(id="dep-browser", node_id="node-browser", status="running",
                          mode="live", model_name="example/chat-model", node_name="演练节点",
                          recipe_name="本地测试模型", created_at="2026-01-01T00:00:00Z",
                          ready_at="2026-01-01T00:02:00Z", elapsed_seconds=120)
        probe = dict(stage="unknown", stage_label="探测异常", ready=False, mode="live",
                     ready_at=deployment["ready_at"], elapsed_seconds=120, recent_logs=[])
        node = dict(id=deployment["node_id"], name="演练节点", source_type="colab",
                    status="running", mode="live", gpu_type="T4", keep_alive_enabled=True,
                    keep_alive_interval_seconds=300, keep_alive_count=285,
                    last_keep_alive_at="2026-01-02T09:08:00Z", last_keep_alive_error=warning)
        heartbeat = dict(ok=False, alive=True, session_gone=False, error_message=warning,
                         message="本次心跳探测失败", token_refreshed=False)

        def list_pattern(path):
            return re.compile(re.escape(origin + path) + r"(?:\?.*)?$")

        page.route(list_pattern("/api/recipes/deployments"),
                   lambda route: route.fulfill(json={"items": [deployment], "total": 1}))
        page.route(list_pattern("/api/pool/nodes"),
                   lambda route: route.fulfill(json={"items": [node], "total": 1}))
        page.route("**/api/recipes/deployments/dep-browser/live-status",
                   lambda route: route.fulfill(json=probe))
        page.route("**/api/pool/nodes/node-browser/heartbeat",
                   lambda route: route.fulfill(json=heartbeat))
        page.goto(origin + "/#/deployments")
        expect(page.get_by_text("探测异常", exact=True)).to_be_visible()
        expect(page.get_by_title(warning, exact=True)).to_be_visible()
        with self.subTest(case="探测未知保留首次启动耗时"):
            expect(page.get_by_title("从部署创建时刻实时累计启动耗时", exact=True)).to_have_count(0, timeout=1500)
            expect(page.get_by_text(re.compile(r"启动耗时 .*2\s*分"))).to_be_visible()
        with self.subTest(case="成功心跳与本次失败分开"):
            expect(page.get_by_text(re.compile("上次成功心跳"))).to_be_visible(timeout=1500)

        button = page.get_by_role("button", name="立即心跳", exact=True)
        stack = page.get_by_test_id("nexus-toast-stack")
        button.click()
        failed = stack.locator(":scope > div").filter(has_text=heartbeat["message"])
        with self.subTest(case="HTTP 200 也能返回心跳失败"):
            expect(failed).to_be_visible()
            self.assertEqual(failed.locator(".text-rose-500").count(), 1, "失败回执误标成功")
            expect(failed).not_to_contain_text("已刷新")

        heartbeat.update(ok=True, message="本地模拟心跳成功", error_message="", gpu_temperature_c=31)
        node["last_keep_alive_error"] = ""
        button.click()
        success = stack.locator(":scope > div").filter(has_text=heartbeat["message"])
        with self.subTest(case="成功回执携带节点快照不等于新遥测"):
            expect(success).to_be_visible()
            expect(success).not_to_contain_text("已刷新")
            expect(page.get_by_title(warning, exact=True)).to_have_count(0)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
