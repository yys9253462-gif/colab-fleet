"""演练部署向导、显存矩阵、在线重配共享的显存预检。用法：python web/tests/vram_preflight.py <程序>。"""
import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


RECIPE = "model-gpt-oss-120b-gguf"


class VramPreflightTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        service = simulation(BINARY)
        cls.origin, cls.password, cls.browser, api, headers, _ = service.__enter__()
        cls.addClassCleanup(service.__exit__, None, None, None)
        cls.api, cls.headers = api, headers

        def post(path, body):
            resp = api.post(path, headers=headers, data=body)
            assert resp.ok, (path, resp.status)
            return resp.json()

        account = post("/api/accounts", {"alias": "显存测试", "email": "test@example.invalid", "cu_balance": 100})
        task = post("/api/racer/start", {"account_ids": [account["id"]], "gpu_priority": ["G4-96GB"],
                                         "max_attempts": 1, "execute_sync": True})
        cls.node_id = task["winner_node_id"]
        cls.dep = post("/api/recipes/deploy", {"recipe_id": RECIPE, "node_id": cls.node_id,
                                               "force_override": True, "params": {"ctx_size": 131072}})

    def open(self, width, view, intercepted=True):
        context = login(self.browser, width, self.origin, self.password)
        self.addCleanup(context.close)
        page = context.new_page()
        self.page_errors = []
        page.on("pageerror", lambda error: self.page_errors.append(str(error)))
        self.requests = []
        self.pending = []
        self.fail_next = False
        self.delay_context = None

        def preview(route):
            body = route.request.post_data_json
            self.requests.append(body)
            context_length = body.get("context_length") or 16384
            needed = {16384: 64, 32768: 62.7, 65536: 84.4, 131072: 67.4}.get(context_length, 66.1)
            response = {"input": body, "required_vram_gb": needed, "estimated_disk_gb": 65,
                        "estimate_basis": "architecture" if body.get("recipe_id") else "generic",
                        "disk_limit_gb": 195, "breakdown": {"weights_gb": 58, "kv_cache_gb": 4,
                        "runtime_overhead_gb": needed - 62}, "recommended_gpu": "G4", "tiers": [],
                        "node_capacities": [{"node_id": self.node_id, "total_vram_gb": 95.59,
                        "occupied_vram_gb": 6, "replace_occupied_vram_gb": 1.5, "active_deployments": 1}]}
            if self.fail_next:
                self.fail_next = False
                route.fulfill(status=503, json={"detail": "显存服务暂时离线"})
            elif self.delay_context == context_length:
                self.pending.append((route, response))
            else:
                route.fulfill(json=response)
        if intercepted:
            page.route("**/api/recipes/vram-matrix", preview)
        page.goto(self.origin + ("/#/deployments" if view == "tuning" else "/#/recipes?search=gpt-oss-120b"))
        if view == "tuning":
            page.get_by_role("button", name="调优参数").first.click()
            page.get_by_role("button", name=re.compile("精度与上下文")).click()
        else:
            page.get_by_role("button", name="一键部署" if view == "deploy" else "测算", exact=True).click()
        return page, page.get_by_role("dialog")

    def test_deploy_uses_current_estimate_and_retries(self):
        for width in (1440, 390):
            with self.subTest(width=width):
                page, modal = self.open(width, "deploy")
                modal.get_by_role("button", name="128K", exact=True).click()
                expect(modal).to_contain_text("67.4", timeout=2600)
                self.assertEqual(self.requests[-1]["recipe_id"], RECIPE)
                self.assertTrue(self.requests[-1]["include_node_capacity"])
                self.assertEqual(self.requests[-1]["quantization"], "Q4_K_M")
                expect(modal).to_contain_text("73.4")
                expect(modal).to_contain_text("按模型结构估算")
                modal.get_by_role("button", name=re.compile("替换旧模型（")).click()
                expect(modal).to_contain_text("68.9")
                expect(modal.get_by_role("button").last).to_be_disabled()
                modal.get_by_role("button", name=re.compile("同卡混部（")).click()
                self.fail_next = True
                modal.get_by_role("button", name="32K", exact=True).click()
                retry = modal.get_by_role("button", name=re.compile("重试"))
                expect(retry).to_be_visible()
                submit = modal.get_by_role("button").last
                expect(submit).to_be_disabled()
                expect(modal).not_to_contain_text("73.4")
                retry.click()
                expect(modal).to_contain_text("62.7")
                self.delay_context = 65536
                with page.expect_request(lambda r: r.url.endswith("/vram-matrix") and r.post_data_json["context_length"] == 65536):
                    modal.get_by_role("button", name="64K", exact=True).click()
                modal.get_by_role("button", name="128K", exact=True).click()
                expect(modal).to_contain_text("67.4")
                self.assertEqual(len(self.pending), 1)
                old_route, old_result = self.pending.pop()
                old_route.fulfill(json=old_result)
                expect(modal).to_contain_text("73.4")
                expect(modal).not_to_contain_text("84.4")
                self.assertEqual(self.page_errors, [])
                page.context.close()

    def test_reconfigure_checks_other_deployments(self):
        for width in (1440, 390):
            with self.subTest(width=width):
                page, modal = self.open(width, "tuning")
                expect(modal).to_contain_text("67.4", timeout=2600)
                body = self.requests[-1]
                self.assertEqual(body["recipe_id"], RECIPE)
                self.assertEqual(body["reconfigure_deployment_id"], self.dep["id"])
                self.assertEqual(body["context_length"], 131072)
                self.assertEqual(body["model_id"], self.dep["model_name"])
                modal.get_by_role("button", name=re.compile("^64K")).click()
                expect(modal).to_contain_text("90.4")
                expect(modal.get_by_role("checkbox")).to_be_visible()
                self.assertEqual(self.page_errors, [])
                page.context.close()

    def test_recipe_matrix_uses_real_quant_and_id(self):
        for width in (1440, 390):
            with self.subTest(width=width):
                page, modal = self.open(width, "matrix")
                expect(modal.get_by_text("总计预估显存")).to_be_visible()
                self.assertEqual(self.requests[-1].get("recipe_id"), RECIPE)
                self.assertEqual(self.requests[-1]["quantization"], "Q4_K_M")
                self.assertFalse("model_params_b" in self.requests[-1])
                modal.get_by_label("上下文长度").select_option("131072")
                expect(modal).to_contain_text("67.4")
                self.assertEqual(self.requests[-1]["context_length"], 131072)
                modal.get_by_role("button", name="8B 轻快").click()
                expect(modal).to_contain_text("通用估算")
                self.assertNotIn("recipe_id", self.requests[-1])
                self.assertEqual(self.requests[-1]["model_params_b"], 8)
                self.assertEqual(self.page_errors, [])
                page.context.close()

    def test_catalog_compare_uses_unrounded_margin(self):
        context = login(self.browser, 1440, self.origin, self.password)
        self.addCleanup(context.close)
        page = context.new_page()
        pool = self.api.get("/api/pool/nodes", headers=self.headers).json()
        node = next(n for n in pool["items"] if n["id"] == self.node_id)
        catalog = self.api.get("/api/recipes", headers=self.headers).json()
        recipe = next(r for r in catalog["items"] if r["id"] == RECIPE)
        # 原始占比 92.2%，四舍五入成 92% 后恰好跨越安全线。
        recipe["default_vram_gb"] = node["vram_total_gb"] * .922
        recipe["estimated_vram_gb"] = node["vram_total_gb"] * .5
        page.route("**/api/recipes", lambda route: route.fulfill(json={"items": [recipe], "total": 1}))
        page.goto(self.origin + "/#/recipes")
        page.get_by_title("加入并排对比", exact=True).click()
        page.get_by_role("button", name=re.compile("模型对比")).click()
        expect(page.get_by_role("dialog").get_by_role("button", name=re.compile("去抢推荐显卡"))).to_be_visible(timeout=2000)

    def test_actual_recipe_matrix_matches_both_pages(self):
        response = self.api.post("/api/recipes/vram-matrix", headers=self.headers,
                                 data={"recipe_id": RECIPE, "context_length": 131072, "quantization": "Q4_K_M"})
        self.assertTrue(response.ok)
        report = response.json()
        self.assertEqual(report.get("estimate_basis"), "architecture")
        required = report["required_vram_gb"]
        self.assertLess(required, 95.59 * 0.92)
        for view in ("matrix", "deploy", "tuning"):
            with self.subTest(view=view):
                page, modal = self.open(1440, view, intercepted=False)
                if view == "matrix":
                    modal.get_by_label("上下文长度").select_option("131072")
                    expect(modal).to_contain_text(f"{required:g} GB")
                else:
                    if view == "deploy":
                        modal.get_by_role("button", name="128K", exact=True).click()
                    expect(modal).to_contain_text(f"按模型结构估算 {required:g} GB")
                self.assertEqual(self.page_errors, [])
                page.context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
