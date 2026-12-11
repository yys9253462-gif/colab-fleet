"""通过两个真实演练标签验证停服操作会使原来打开的调参表单失效。"""

import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


class StaleDeploymentTuningTest(unittest.TestCase):
    def test_stopped_deployment_rejects_open_form(self):
        for width in (1440, 390):
            for operation in ("tuning", "reconfigure"):
                with self.subTest(width=width, operation=operation):
                    self.submit_after_stop(width, operation)

    def submit_after_stop(self, width, operation):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            def post(path, data):
                res = api.post(path, headers=headers, data=data)
                self.assertTrue(res.ok, f"{path} 返回 HTTP {res.status}")
                return res.json()

            account = post("/api/accounts", {"alias": "双标签演练", "email": "stale@example.invalid", "cu_balance": 100})
            race = post("/api/racer/start", {"account_ids": [account["id"]], "gpu_priority": ["G4-96GB"],
                                             "max_attempts": 1, "execute_sync": True})
            dep = post("/api/recipes/deploy", {"recipe_id": "model-qwen4-35b-a3b-gguf", "node_id": race["winner_node_id"],
                                               "params": {"ctx_size": 32768}})
            path = "/api/recipes/deployments/" + dep["id"]
            context = login(browser, width, origin, password)
            try:
                tuning, operator = context.new_page(), context.new_page()
                errors = []
                for page in (tuning, operator):
                    page.on("pageerror", lambda err: errors.append(str(err)))
                    page.goto(origin + "/#/deployments")
                tuning.get_by_role("button", name="调优参数", exact=True).click()
                dialog = tuning.get_by_role("dialog")
                if operation == "tuning":
                    dialog.get_by_placeholder("例如 0.7", exact=True).fill("0.55")
                    save = dialog.get_by_role("button", name=re.compile("保存并立即热生效"))
                else:
                    dialog.get_by_role("button", name=re.compile("精度与上下文")).click()
                    dialog.get_by_role("button", name=re.compile(r"^16K\b")).click()
                    save = dialog.get_by_role("button", name="保密钥原地重载", exact=True)
                expect(save).to_be_enabled()
                operator.get_by_role("button", name="下线停服", exact=True).click()
                with operator.expect_response(lambda r: r.url.endswith(path + "/stop")) as stopped:
                    operator.get_by_role("button", name="确认下线停服", exact=True).click()
                self.assertTrue(stopped.value.ok)
                with tuning.expect_response(lambda r: r.url.endswith(path + "/" + operation)) as submitted:
                    save.click()
                reason = submitted.value.json().get("detail", "") if submitted.value.status >= 400 else ""
                self.assertEqual(submitted.value.status, 409, "该部署已由另一标签停服，旧请求应返回冲突。" + reason)
                expect(dialog).to_be_visible()
                expect(dialog).to_contain_text(re.compile("请刷新在线模型"))
                self.assertEqual(errors, [])
                listing = api.get("/api/recipes/deployments", headers=headers).json()["items"]
                self.assertEqual([(item["id"], item["status"]) for item in listing], [(dep["id"], "stopped")])
                self.assertTrue(tuning.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
            finally:
                context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
