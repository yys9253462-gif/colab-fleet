"""用合成部署与本地拦截的推理请求，验证试验场切换模型时的密钥归属。"""

import json
import re
import secrets
import sys
import unittest
from urllib.parse import quote, urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation
from playground_voice_choices import reference_wav


MODELS = {"audio": "hexgrad/Kokoro-82M", "chat": "OpenUncensored/Qwen4-35B-A3B-Uncensored"}
ENDPOINTS = {"chat": "/v1/chat/completions", "audio": "/v1/audio/speech"}
LABELS = {"audio": "音频专属", "chat": "对话专属", "manual": "手工输入"}


class PlaygroundKeyScopeTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        server = simulation(BINARY)
        cls.origin, cls.password, cls.browser, *_ = server.__enter__()
        cls.addClassCleanup(server.__exit__, None, None, None)

    def run_case(self, check):
        for width in (1440, 390):
            with self.subTest(width=width):
                context = login(self.browser, width, self.origin, self.password)
                try:
                    self.page = context.new_page()
                    self.page.set_default_timeout(5000)
                    self.page.add_init_script("localStorage.setItem('nexus_v2_privacy','1')")
                    self.keys = {k: "fixture-" + secrets.token_hex(16) for k in LABELS}
                    self.calls, self.blocked = [], []
                    self.page.route("**/*", self.route)
                    self.picker = self.page.get_by_label("选择在线模型", exact=True)
                    check()
                finally:
                    context.close()
                self.assertEqual(self.blocked, [], "不允许自动签发、修改密钥、外联或发起其他操作")

    def deployments(self):
        for kind, model in MODELS.items():
            proto = "audio-speech" if kind == "audio" else "openai-chat"
            access = dict(model_name=model, protocol=proto, base_url=self.origin + "/v1",
                          api_key_id="demo-" + kind, api_key_prefix="演练", api_key=self.keys[kind])
            yield dict(id="dep-" + kind, model_name=model, node_id="node-" + kind, node_name="演练节点",
                       recipe_id="model-kokoro-82m" if kind == "audio" else "model-qwen4",
                       recipe_name=model, status="running", mode="simulation", params={}, runtime_tuning={},
                       created_at="2026-12-10T00:00:00Z", ready_at="2026-12-10T00:01:00Z",
                       tuning_protocol=proto, gateway_access=access)

    def route(self, route):
        req = route.request
        path = urlsplit(req.url).path
        if not req.url.startswith(self.origin + "/"):
            self.blocked.append("外部请求")
            return route.abort()
        if path == "/api/recipes/deployments" and req.method == "GET":
            return route.fulfill(json=dict(items=list(self.deployments()), total=2, running_count=2))
        if path.endswith("/live-status") and req.method == "GET":
            return route.fulfill(json=dict(deployment_id=path.split("/")[-2], stage="ready", ready=True,
                                           mode="simulation", recent_logs=[]))
        if path == "/api/gateway/playground/tasks":
            return route.fulfill(json=dict(items=[], total=0))
        if req.method == "GET":
            return route.continue_()
        if req.method != "POST" or path not in ENDPOINTS.values():
            self.blocked.append("签发或修改密钥" if path.startswith("/api/gateway/keys") else "非预期写入")
            return route.abort()
        # 只比较临时合成值，结果中不记录请求头、密钥或请求正文。
        kind = next(k for k, endpoint in ENDPOINTS.items() if path == endpoint)
        credential = req.header_value("authorization")
        source = next((k for k, value in self.keys.items() if credential == "Bearer " + value), None)
        self.calls.append((kind, req.post_data_json.get("model"), LABELS.get(source, "未带入预期值")))
        if source not in (kind, "manual"):
            error = dict(type="permission_error", code="insufficient_scope",
                         message=f"当前网关密钥缺少访问该协议所需的作用域权限（需要 {kind} 之一权限）")
            return route.fulfill(status=403, json={"error": error})
        if kind == "audio":
            return route.fulfill(content_type="audio/wav", body=reference_wav())
        chunk = {"choices": [{"delta": {"content": "对话演练成功"}}]}
        return route.fulfill(content_type="text/event-stream; charset=utf-8",
                             body="data: " + json.dumps(chunk) + "\n\ndata: [DONE]\n\n")

    def from_card(self, kind):
        self.page.goto(self.origin + "/#/deployments")
        label = "立即试听配音" if kind == "audio" else "立即试聊"
        self.page.get_by_role("button", name=label, exact=True).click()
        expect(self.picker).to_have_value(MODELS[kind])

    def send(self, kind, source):
        expect(self.picker).to_have_value(MODELS[kind])
        expect(self.page.locator(f'[role="tab"][data-mode="{kind}"]')).to_have_attribute("aria-selected", "true")
        entry = self.page.get_by_placeholder(re.compile("输入测试消息" if kind == "chat" else "^输入需要朗读的台词"))
        entry.fill("本地演练")
        count = len(self.calls)
        with self.page.expect_response(lambda r: r.url.endswith(ENDPOINTS[kind]) and r.request.method == "POST") as response:
            if kind == "chat":
                entry.press("Enter")
            else:
                self.page.get_by_role("button", name="立即合成并试听音频").click()
        self.assertEqual(self.calls[count:], [(kind, MODELS[kind], LABELS[source])], "模型与请求授权不匹配")
        allowed = source in (kind, "manual")
        self.assertEqual(response.value.status, 200 if allowed else 403)
        if allowed and kind == "chat":
            expect(self.page.get_by_text("对话演练成功", exact=True).first).to_be_visible()

    def enter_key(self, source):
        self.page.get_by_role("button", name="换", exact=True).click()
        entry = self.page.get_by_label("统一网关接口密钥", exact=True)
        expect(entry).to_be_visible()
        entry.fill(self.keys[source])
        entry.press("Enter")
        expect(entry).to_be_hidden()

    def test_audio_card_to_chat(self):
        def check():
            self.from_card("audio")
            self.page.locator('[role="tab"][data-mode="chat"]').click()
            self.send("chat", "chat")
        self.run_case(check)

    def test_chat_card_to_audio(self):
        def check():
            self.from_card("chat")
            self.picker.select_option(MODELS["audio"])
            self.send("audio", "audio")
        self.run_case(check)

    def test_legacy_session_with_wrong_deployment(self):
        def check():
            # 模拟旧版只有会话值、没有来源标记的标签页，在应用脚本运行前初始化。
            self.page.add_init_script("sessionStorage.setItem('nexus_v2_playground_session_api_key', "
                                      + json.dumps(self.keys["audio"]) + ")")
            self.page.goto(self.origin + "/#/playground?tab=chat&model=" + quote(MODELS["chat"], safe=""))
            self.send("chat", "chat")
        self.run_case(check)

    def test_direct_model_url(self):
        def check():
            self.page.goto(self.origin + "/#/playground?tab=chat&model=" + quote(MODELS["chat"], safe=""))
            expect(self.picker).to_have_value(MODELS["chat"])
            expect(self.page.get_by_role("button", name="换", exact=True)).to_be_visible()
            self.send("chat", "chat")
        self.run_case(check)

    def test_manual_key_survives_model_change_and_reload(self):
        def check():
            self.from_card("audio")
            self.enter_key("manual")
            self.picker.select_option(MODELS["chat"])
            expect(self.picker).to_have_value(MODELS["chat"])
            self.page.reload()
            self.send("chat", "manual")
            self.page.locator('[role="tab"][data-mode="audio"]').click()
            self.send("audio", "manual")
        self.run_case(check)

    def test_scope_denial_requires_explicit_recovery(self):
        def check():
            self.from_card("chat")
            # 即使手填内容与另一部署的密钥相同，刷新后也应尊重这次明确选择。
            self.enter_key("audio")
            self.page.reload()
            self.send("chat", "audio")
            recover = self.page.get_by_role("button", name="使用模型专属密钥", exact=True)
            expect(recover).to_be_visible()
            recover.click()
            expect(recover).to_be_hidden()
            self.assertEqual(len(self.calls), 1, "换钥不能自动重放用户消息")
            self.send("chat", "chat")
            self.assertEqual(len(self.calls), 2, "只允许用户主动发出的两次请求")
        self.run_case(check)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
