"""仅保存和读回静态配方，不执行命令或部署。"""
import json
import re
import sys
import unittest
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


class RecipeWorkflowEditorTest(unittest.TestCase):
    def test_saved_command_follows_edited_input(self):
        with simulation(BINARY) as (origin, pwd, browser, api, headers, data):
            for width in (1440, 390):
                ctx = login(browser, width, origin, pwd)
                try:
                    for action in ("修改高级命令", "删除高级命令", "只改快捷命令", "只改其他参数", "明确使用快捷覆盖"):
                        with self.subTest(width=width, action=action):
                            page = ctx.new_page()
                            try:
                                self.check(page, origin, api, headers, str(width) + action, action)
                            finally:
                                page.close()
                finally:
                    ctx.close()
        self.assertFalse(Path(data).exists())

    def check(self, page, origin, api, headers, label, action):
        original, advanced, shortcut = "fixture-engine --port 8111", "fixture-engine --port 8222", "fixture-engine --port 8333"
        created = api.post("/api/recipes/import", headers=headers, data={
            "name": label, "category": "llm", "model_repo": "example/workflow-fixture",
            "workflow_json": {"engine": "vllm", "port": 8111, "start_command": original, "use_custom_start_command": True}
        })
        self.assertTrue(created.ok, created.status)
        endpoint = origin + "/api/recipes/" + created.json()["id"]
        page.goto(origin + "/#/recipes")
        page.get_by_placeholder(re.compile("搜模型名")).fill(label)
        card = page.locator("article").filter(has=page.get_by_title(label, exact=True))
        card.get_by_role("button", name="编辑自定义配方").click()
        dialog = page.get_by_role("dialog")
        quick = dialog.get_by_label(re.compile("自定义启动命令"))
        expect(quick).to_have_value(original)
        dialog.get_by_role("button", name=re.compile("高级工作流配置")).click()
        editor = dialog.locator('textarea[rows="6"]')
        workflow = json.loads(editor.input_value())
        expected_command = original
        if action in ("修改高级命令", "明确使用快捷覆盖"):
            workflow["start_command"] = advanced
            expected_command = advanced
        elif action == "删除高级命令":
            del workflow["start_command"]
            workflow["use_custom_start_command"] = False
            expected_command = ""
        elif action == "只改其他参数":
            workflow["port"] = 8444
        if action != "只改快捷命令":
            editor.fill(json.dumps(workflow))
        if action in ("只改快捷命令", "明确使用快捷覆盖"):
            quick.fill(shortcut)
            expected_command = shortcut
        with page.expect_response(lambda r: r.url == endpoint and r.request.method == "PATCH") as receipt:
            dialog.get_by_role("button", name="保存修改").click()
        self.assertTrue(receipt.value.ok, receipt.value.status)
        expect(dialog).to_have_count(0)
        listed = api.get("/api/recipes", headers=headers)
        self.assertTrue(listed.ok)
        stored = next(row["workflow_json"] for row in listed.json()["items"] if row["id"] == created.json()["id"])
        self.assertEqual(stored.get("start_command", ""), expected_command, "服务端保存了另一个输入框的值")
        self.assertEqual(stored["port"], workflow["port"])
        if action == "删除高级命令":
            self.assertNotIn("start_command", stored)
            self.assertFalse(stored.get("use_custom_start_command"))
        card.get_by_role("button", name="编辑自定义配方").click()
        expect(quick).to_have_value(expected_command)
        self.assertEqual(api.get("/api/recipes/deployments", headers=headers).json()["total"], 0)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
