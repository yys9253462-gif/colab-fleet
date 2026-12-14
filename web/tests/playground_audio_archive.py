"""在本地演练中切换合成和转写模型，比较原始请求、归档与复用值。"""

import json
import re
import sys
import unittest
from email import policy
from email.parser import BytesParser
from urllib.parse import quote

from playwright.sync_api import TimeoutError as PlaywrightTimeout, expect

from browser_simulation import login, simulation
from playground_voice_choices import check_layout, choice, issue_key, reference_wav, watch_errors


SPEECH = ("hexgrad/Kokoro-82M", "k2-fsa/OmniVoice")
ASR = ("openai/whisper-large-v3-turbo", "iic/SenseVoiceSmall")
COMPAT = "fixture/speech-compatible"
REUSE_TITLE = "复用该条记录的模态、模型与提示词"


def models_fixture():
    return [{"id": f"fixture-dep-{i}", "model_name": model, "node_id": f"listed-node-{i}",
             "recipe_id": recipe, "status": "running", "tuning_protocol": protocol}
            for i, (model, recipe, protocol) in enumerate([
                (SPEECH[0], "model-kokoro-82m", "openai-audio-speech"),
                (SPEECH[1], "model-omnivoice", "openai-audio-speech"),
                (ASR[0], "model-whisper-large-v3-turbo", "audio-transcriptions"),
                (ASR[1], "model-funasr-sensevoice-small", "audio-transcriptions"),
                (COMPAT, "recipe-speech-compatible", "openai-audio-speech")])]


class PlaygroundAudioArchiveTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        server = simulation(BINARY)
        cls.origin, cls.password, cls.browser, *_ = server.__enter__()
        cls.addClassCleanup(server.__exit__, None, None, None)

    def run_panel(self, tab, models, test):
        for width in (1440, 390):
            with self.subTest(tab=tab, width=width):
                context = login(self.browser, width, self.origin, self.password)
                try:
                    page = context.new_page()
                    page.set_default_timeout(5000)
                    errors = watch_errors(page)
                    models_list = models_fixture()
                    page.route(self.origin + "/api/recipes/deployments?status=active&limit=200",
                               lambda r: r.fulfill(json={"items": models_list, "total": len(models_list)}))
                    page.goto(self.origin + "/#/playground?tab=" + tab + "&model=" + quote(models[0], safe=""))
                    select = page.get_by_label("选择在线模型")
                    expect(select).to_have_value(models[0])
                    issue_key(page)
                    test(page, select, width)
                    check_layout(page)
                    self.assertFalse(errors)
                finally:
                    context.close()

    @staticmethod
    def finish_response(page, route, body, content_type, node):
        headers = {"Content-Type": content_type, "X-Nexus-Mode": "simulation"}
        if node:
            headers["X-Nexus-Node-Id"] = node
        with page.expect_response(lambda r: r.request.method == "POST" and r.url.endswith("/api/gateway/playground/tasks")) as event:
            route.fulfill(body=body, headers=headers)
        saved = event.value
        assert saved.ok, f"本地归档返回 HTTP {saved.status}"
        return saved.json()

    def test_speech_keeps_request_and_long_text(self):
        def speech(page, select, width):
            marker = f"长台词{width}"
            # 第 500 个 JavaScript 码元位于代理对内部，还应保留之后的中文与末尾标记。
            text = marker + "声" * (499 - len(marker)) + "🎙" + "音" * 58 + "尾标🌙"
            entry = page.get_by_placeholder(re.compile("^输入需要朗读的台词"))
            entry.fill(text)
            choice(page).select_option("af_heart")
            pending = []
            page.route("**/v1/audio/speech", lambda r: pending.append(r))
            with page.expect_request(lambda r: r.url.endswith("/v1/audio/speech")):
                page.get_by_role("button", name="立即合成并试听音频").click()
            choice(page).select_option("af_bella")
            select.select_option(SPEECH[1])
            expect(select).to_have_value(SPEECH[1])
            route = pending.pop()
            self.assertEqual(route.request.post_data_json,
                             {"model": SPEECH[0], "input": text, "voice": "af_heart"})
            node = "actual-audio-node" if width == 1440 else None
            saved = self.finish_response(page, route, reference_wav(), "audio/wav", node)
            page.get_by_placeholder("搜模型或提示词...").fill(marker)
            page.get_by_title(REUSE_TITLE).first.click()
            expect(entry).to_have_value(saved["prompt"])
            self.assertEqual((saved["task_type"], saved["model"], saved.get("node_id"), saved["prompt"] == text,
                              entry.input_value() == text, select.input_value()),
                             ("audio", SPEECH[0], node, True, True, SPEECH[0]))
            self.assertEqual(saved["params"], {"voice_selection": "af_heart", "voice": "af_heart",
                                             "mode": "simulation"})
            expect(choice(page)).to_have_value("af_heart")
        self.run_panel("audio", SPEECH, speech)

    def test_transcription_keeps_submitted_language(self):
        def asr(page, select, width):
            name = f"听写演练-{width}.wav"
            page.locator("main input[type=file]").set_input_files({"name": name, "mimeType": "audio/wav", "buffer": reference_wav()})
            language = page.get_by_placeholder("例如 zh 或 en，留空自动识别语种")
            language.fill("zh")
            pending = []
            page.route("**/v1/audio/transcriptions", lambda r: pending.append(r))
            with page.expect_request(lambda r: r.url.endswith("/v1/audio/transcriptions")):
                page.get_by_role("button", name="立即开始语音转写").click()
            select.select_option(ASR[1])
            expect(select).to_have_value(ASR[1])
            language.fill("en")
            route = pending.pop()
            content_type = route.request.headers["content-type"]
            form = BytesParser(policy=policy.default).parsebytes(
                b"Content-Type: " + content_type.encode("ascii") + b"\r\n\r\n" + route.request.post_data_buffer)
            fields = {part.get_param("name", header="content-disposition"): part.get_payload(decode=True)
                      for part in form.iter_parts() if not part.get_filename()}
            self.assertEqual((fields["model"].decode(), fields["language"]), (ASR[0], b"zh"))
            node = "actual-asr-node" if width == 390 else None
            saved = self.finish_response(page, route, json.dumps({"text": "本地转写完成"}), "application/json", node)
            page.get_by_placeholder("搜模型或提示词...").fill(name)
            page.get_by_title(REUSE_TITLE).first.click()
            expect(language).to_have_value(saved["params"]["language"])
            self.assertEqual((saved["task_type"], saved["model"], saved.get("node_id"), saved["prompt"],
                              select.input_value(), language.input_value()),
                             ("audio", ASR[0], node, name, ASR[0], "zh"))
            self.assertEqual(saved["params"], {"operation": "transcription", "language": "zh", "mode": "simulation"})
        self.run_panel("transcription", ASR, asr)

    def test_speech_speed_is_sent_and_reusable(self):
        def speech(page, select, width):
            text = f"语速保存{width}"
            page.get_by_placeholder(re.compile("^输入需要朗读的台词")).fill(text)
            choice(page).select_option("af_heart")
            speed = page.get_by_placeholder("留空跟热调")
            speed.fill("1.25")
            errors = []
            page.on("pageerror", lambda exc: errors.append(str(exc)))
            pending = []
            page.route("**/v1/audio/speech", lambda r: pending.append(r))
            try:
                with page.expect_request(lambda r: r.url.endswith("/v1/audio/speech"), timeout=2500):
                    page.get_by_role("button", name="立即合成并试听音频").click()
            except PlaywrightTimeout:
                self.fail(f"填写语速后没有发出合成请求，浏览器错误={errors}")
            select.select_option(SPEECH[1])
            route = pending.pop()
            self.assertEqual(route.request.post_data_json["speed"], 1.25)
            saved = self.finish_response(page, route, reference_wav(), "audio/wav", "fixture-speed-node")
            self.assertEqual(saved["params"]["speed"], 1.25)
            page.get_by_placeholder("搜模型或提示词...").fill(text)
            page.get_by_title(REUSE_TITLE).first.click()
            expect(speed).to_have_value("1.25")
            speed.fill("")
            with page.expect_request(lambda r: r.url.endswith("/v1/audio/speech")):
                page.get_by_role("button", name="立即合成并试听音频").click()
            route = pending.pop()
            self.assertNotIn("speed", route.request.post_data_json)
            neutral = self.finish_response(page, route, reference_wav(), "audio/wav", None)
            self.assertNotIn("speed", neutral["params"])
            self.assertNotIn("response_format", neutral["params"])
        self.run_panel("audio", SPEECH, speech)

    def test_compat_speech_keeps_requested_format(self):
        def speech(page, select, width):
            text = f"请求格式核对{width}"
            page.get_by_placeholder(re.compile("^输入需要朗读的台词")).fill(text)
            fmt = page.locator("label").filter(has_text="音频格式").get_by_role("combobox")
            fmt.select_option("mp3")
            pending = []
            page.route("**/v1/audio/speech", lambda route: pending.append(route))
            with page.expect_request(lambda r: r.url.endswith("/v1/audio/speech")):
                page.get_by_role("button", name="立即合成并试听音频").click()
            route = pending.pop()
            self.assertEqual(route.request.post_data_json["response_format"], "mp3")
            fmt.select_option("wav")
            saved = self.finish_response(page, route, reference_wav(), "audio/wav", None)
            self.assertEqual(saved["params"]["response_format"], "mp3")
            self.assertIn("WAV", saved["output_text"])
            page.get_by_placeholder("搜模型或提示词...").fill(text)
            page.get_by_title(REUSE_TITLE).first.click()
            expect(fmt).to_have_value("mp3")
        self.run_panel("audio", (COMPAT,), speech)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
