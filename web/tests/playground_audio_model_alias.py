"""回归手工输入模型名时的音色控件：python web/tests/playground_audio_model_alias.py <程序>。"""

import sys
import unittest
from urllib.parse import quote

from playwright.sync_api import expect

from browser_simulation import login, simulation


class AudioModelAliasTest(unittest.TestCase):
    def test_manual_alias_uses_matching_deployment(self):
        builtin = ("k2-fsa/OmniVoice", "model-omnivoice")
        imported = ("voice-lab/OmniVoice", "recipe-imported")
        cases = [
            ("唯一外部短名", [imported], "OmniVoice", False),
            ("唯一内置短名", [builtin], "OMNIVOICE", True),
            ("内置外部短名冲突", [builtin, imported], "OmniVoice", False),
            ("真实完整内置名称优先", [imported, builtin], "K2-FSA/omnivoice", True),
            ("真实完整外部名称优先", [builtin, imported], "voice-lab/OmniVoice", False),
            ("同名自定义完整名优先", [builtin, ("OmniVoice", "recipe-bare")], "omnivoice", False),
            ("未部署内置仍可手输", [("vendor/unrelated", "recipe-other")], "OmniVoice", True),
        ]
        with simulation(BINARY) as (origin, pwd, browser, *_):
            context = login(browser, 1440, origin, pwd)
            try:
                for name, deployments, model, builtin_controls in cases:
                    with self.subTest(case=name):
                        page = context.new_page()
                        try:
                            items = [
                                {"id": f"deploy-{i}", "node_id": f"node-{i}", "recipe_id": recipe_id,
                                 "model_name": model_name, "status": "running",
                                 "gateway_access": {"protocol": "audio-speech"}}
                                for i, (model_name, recipe_id) in enumerate(deployments)
                            ]
                            page.route("**/api/recipes/deployments*", lambda route: route.fulfill(
                                json={"items": items, "total": len(items)}))
                            first = deployments[0][0]
                            page.goto(origin + "/#/playground?tab=audio&model=" + quote(first, safe=""))
                            expect(page.get_by_label("选择在线模型")).to_have_value(first)
                            page.get_by_title("切换为手动输入模型标识").click()
                            manual = page.get_by_label("当前测试模型标识")
                            manual.fill(model)
                            manual.press("Tab")
                            expect(manual).to_have_value(model)
                            expect(page.get_by_text("音频格式", exact=True)).to_be_visible()
                            manager = page.get_by_role("button", name="管理音色", exact=True)
                            expect(manager).to_have_count(1 if builtin_controls else 0, timeout=2500)
                            fixed_format = page.get_by_text("默认 WAV 无损", exact=True)
                            expect(fixed_format).to_have_count(1 if builtin_controls else 0)
                        finally:
                            page.close()
            finally:
                context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
