"""在演练模式回放同一组启动日志，覆盖部署向导和在线模型卡。"""
import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


class DeploymentDiagnosticsBrowserTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        service = simulation(BINARY)
        cls.origin, cls.password, cls.browser, api, headers, _ = service.__enter__()
        cls.addClassCleanup(service.__exit__, None, None, None)
        response = api.post("/api/accounts", headers=headers, data={
            "alias": "启动诊断测试", "email": "test@example.invalid", "cu_balance": 100})
        assert response.ok, response.status
        task = api.post("/api/racer/start", headers=headers, data={
            "account_ids": [response.json()["id"]], "gpu_priority": ["G4-96GB"],
            "max_attempts": 1, "execute_sync": True})
        assert task.ok, task.status
        cls.node_id = task.json()["winner_node_id"]

    def replay(self, entry, lines, evidence):
        context = login(self.browser, 1440, self.origin, self.password)
        try:
            page = context.new_page()
            page_errors = []
            page.on("pageerror", lambda error: page_errors.append(str(error)))
            deploy = dict(id="dep-diagnostic", node_id=self.node_id, node_name="演练节点",
                          recipe_name="本地日志回放", model_name="example/test", status="failed",
                          created_at="2026-01-01T00:00:00Z", logs=lines, mode="simulation",
                          gateway_access={"base_url": self.origin + "/v1", "model_name": "example/test"})
            probe = dict(stage="failed", stage_label="进程已退出", ready=False,
                         elapsed_seconds=23, recent_logs=lines, mode="simulation")
            page.route("**/api/recipes/deployments/dep-diagnostic/live-status",
                       lambda route: route.fulfill(json=probe))
            if entry == "部署向导":
                page.route("**/api/recipes/vram-matrix", lambda route: route.fulfill(json={
                    "input": route.request.post_data_json, "required_vram_gb": 60,
                    "estimate_basis": "architecture", "estimated_disk_gb": 64, "disk_limit_gb": 195,
                    "breakdown": {"weights_gb": 56, "kv_cache_gb": 2, "runtime_overhead_gb": 2},
                    "tiers": [], "node_capacities": [{"node_id": self.node_id, "total_vram_gb": 96,
                        "occupied_vram_gb": 0, "replace_occupied_vram_gb": 0, "active_deployments": 0}]}))
                page.route("**/api/recipes/deploy", lambda route: route.fulfill(json=deploy))
                page.goto(self.origin + "/#/recipes?search=gpt-oss-120b")
                page.get_by_role("button", name="一键部署", exact=True).click()
                panel = page.get_by_role("dialog")
                panel.get_by_role("button", name="确认一键部署", exact=True).click()
            else:
                page.route(re.compile(r"/api/recipes/deployments(?:\?.*)?$"),
                           lambda route: route.fulfill(json={"items": [deploy], "total": 1}))
                page.goto(self.origin + "/#/deployments")
                page.get_by_role("button", name=re.compile("^失败")).click()
                panel = page
                panel.get_by_role("button", name="展开日志", exact=True).click()
            expect(panel.get_by_text(re.compile("排障诊断："))).to_be_visible()
            matched = panel.get_by_text("命中日志：", exact=False)
            if evidence:
                expect(matched).to_contain_text(evidence)
            else:
                expect(matched).to_have_count(0, timeout=1500)
                expect(panel.get_by_text("最近的启动日志没有给出具体错误原因。", exact=False)).to_be_visible()
            for line in lines[-2:]:
                package_line = panel.get_by_text(line, exact=True)
                expect(package_line).to_be_visible()
                expect(package_line).to_have_class(re.compile(r"\btext-slate-300\b"))
            self.assertEqual(page_errors, [])
        finally:
            context.close()

    def test_diagnosis_in_both_views(self):
        for entry in ("部署向导", "在线模型"):
            for error in ("", "RuntimeError: worker initialization aborted"):
                with self.subTest(entry=entry, error=error):
                    lines = ["[自检通过] 当前 vLLM 已原生支持架构：Qwen4MoeForConditionalGeneration"]
                    if error:
                        lines.append(error)
                    lines += ["+ pip-error-handler==1.0", "+ z3-solver==4.15.4.0"]
                    self.replay(entry, lines, error)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
