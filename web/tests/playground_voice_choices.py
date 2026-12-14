"""用本地演练程序运行音色选择回归：python web/tests/playground_voice_choices.py <程序>。"""

import base64
import io
import re
import sqlite3
import sys
import unittest
import wave
from contextlib import closing
from pathlib import Path
from urllib.parse import quote

from playwright.sync_api import expect

from browser_simulation import login, simulation


RECIPES = {
    "vox": "model-voxcpm2", "kokoro": "model-kokoro-82m", "qwen": "model-qwen3-tts-customvoice",
    "design": "model-qwen3-tts-voicedesign", "omni": "model-omnivoice",
    "music": "model-minimax-music3", "clone": "model-chatterbox-mtl",
    "asr": "model-whisper-large-v3-turbo", "sense": "model-funasr-sensevoice-small",
}

# hexgrad/Kokoro-82M 的 VOICES.md 与 voices 目录，版本 f3ff3571791e39611d31c381e3a41a3af07b4987。
KOKORO = set("""
zf_xiaobei zf_xiaoni zf_xiaoxiao zf_xiaoyi zm_yunjian zm_yunxi zm_yunxia zm_yunyang
af_alloy af_aoede af_bella af_heart af_jessica af_kore af_nicole af_nova af_river af_sarah af_sky
am_adam am_echo am_eric am_fenrir am_liam am_michael am_onyx am_puck am_santa
bf_alice bf_emma bf_isabella bf_lily bm_daniel bm_fable bm_george bm_lewis
jf_alpha jf_gongitsune jf_nezumi jf_tebukuro jm_kumo ef_dora em_alex em_santa ff_siwis
hf_alpha hf_beta hm_omega hm_psi if_sara im_nicola pf_dora pm_alex pm_santa
""".split())
QWEN = set("Vivian Serena Uncle_Fu Dylan Eric Ryan Aiden Ono_Anna Sohee".split())
REFERENCE = "回归录音"
TRAINED = {"voxcpm2": "回归星声", "qwen3tts": "回归千问", "omnivoice": "回归全声"}


def reference_wav():
    out = io.BytesIO()
    with wave.open(out, "wb") as wav:
        wav.setparams((1, 2, 16000, 0, "NONE", "not compressed"))
        wav.writeframes(bytes(16000 * 2 * 4))
    return out.getvalue()


def prepare_voices(api, headers, data):
    wav = base64.b64encode(reference_wav()).decode("ascii")
    response = api.post("/api/gateway/voices", headers=headers, data={"name": REFERENCE, "audio_b64": wav})
    assert response.ok, f"创建演练录音失败 HTTP {response.status}"
    # 在演练服务的临时库中写入训练元数据，验证正式网关的系列匹配，无需加载权重。
    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
        for index, (family, name) in enumerate(TRAINED.items()):
            db.execute("""INSERT INTO voice_profiles
                (id, name, name_key, kind, train_model, created_at, updated_at)
                VALUES (?, ?, ?, 'lora', ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)""",
                       (f"voice-{index:012x}", name, name, family))


def prepare_models(api, headers):
    def post(path, value):
        response = api.post(path, headers=headers, data=value, timeout=60000)
        assert response.ok, f"准备演练模型失败：{path} HTTP {response.status}"
        return response.json()

    models = {}
    for key, recipe in RECIPES.items():
        account = post("/api/accounts", {"alias": key, "email": key + "@example.invalid", "cu_balance": 100})
        task = post("/api/racer/start", {"account_ids": [account["id"]], "gpu_priority": ["G4-96GB"],
                                         "max_attempts": 1, "execute_sync": True})
        dep = post("/api/recipes/deploy", {"recipe_id": recipe, "node_id": task["winner_node_id"]})
        models[key] = dep["model_name"]
    return models


def open_audio(page, origin, model):
    page.goto(origin + "/#/playground?tab=audio&model=" + quote(model, safe=""))
    expect(page.get_by_label("选择在线模型")).to_have_value(model)


def choice(page):
    return page.get_by_role("combobox", name="说话人音色", exact=True)


def issue_key(page):
    with page.expect_response(lambda r: r.url.endswith("/api/gateway/keys") and r.request.method == "POST") as event:
        page.get_by_role("button", name="签发", exact=True).click()
    assert event.value.ok, "演练密钥签发失败"


def select_label(selector, pattern):
    option = selector.locator("option").filter(has_text=pattern)
    expect(option).to_have_count(1)
    value = option.get_attribute("value")
    selector.select_option(value=value)
    expect(selector).to_have_value(value)
    return value


def check_layout(page):
    assert page.evaluate("document.documentElement.scrollWidth <= window.innerWidth + 1"), "页面产生横向溢出"


def watch_errors(page, allow_http=False):
    errors = []
    page.on("pageerror", lambda error: errors.append(str(error)))

    def console(message):
        if message.type == "error" and not (allow_http and message.text.startswith("Failed to load resource: the server responded with a status of ")):
            errors.append(message.text)

    page.on("console", console)
    return errors


def generate(page, model, text, expected_input=None, voice=None, design=None):
    page.get_by_placeholder(re.compile("^输入(需要朗读的台词|歌词)")).fill(text)
    with page.expect_response(lambda r: r.url.endswith("/api/gateway/playground/tasks") and r.request.method == "POST") as archived:
        with page.expect_response(lambda r: r.url.endswith("/v1/audio/speech") and r.request.method == "POST") as speech:
            page.get_by_role("button", name="立即合成并试听音频", exact=True).click()
        result = speech.value
        assert result.status == 200, f"合成 HTTP {result.status}"
        body = result.request.post_data_json
        assert body["model"] == model and body["input"] == (expected_input or text), (model, body.get("input"))
        assert (body.get("voice") == voice) and (voice is not None or "voice" not in body), "网关请求携带错误音色"
    result = archived.value
    assert result.ok, f"归档 HTTP {result.status}"
    saved = result.json()
    assert saved["prompt"] == text and saved["model"] == model, "归档中的台词或模型错误"
    # 直接检查用户播放器已经读到采样。Web Audio 解码也是产品写入归档的前提。
    page.wait_for_function("""() => {
        const el = document.querySelector('main audio[src^="blob:"]');
        return el && !el.error && el.readyState >= 2 && Number.isFinite(el.duration) && el.duration > 0;
    }""")
    if design is not None:
        assert saved["params"].get("voice_design") == design, "归档缺少音色设计"
    return saved["params"]


def replay(page, text, model):
    page.get_by_placeholder("搜模型或提示词...").fill(text)
    page.get_by_title("复用该条记录的模态、模型与提示词").first.click()
    expect(page.get_by_label("选择在线模型")).to_have_value(model)
    expect(page.get_by_placeholder(re.compile("^输入(需要朗读的台词|歌词)"))).to_have_value(text)


class PlaygroundVoiceChoicesTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        host = simulation(BINARY)
        cls.origin, cls.password, cls.browser, api, headers, data = host.__enter__()
        cls.addClassCleanup(host.__exit__, None, None, None)
        cls.models = prepare_models(api, headers)
        prepare_voices(api, headers, data)

    def test_controls(self):
        for width in (1440, 390):
            context = login(self.browser, width, self.origin, self.password)
            try:
                for key in ("vox", "kokoro", "qwen", "library"):
                    with self.subTest(width=width, model=key):
                        page = context.new_page()
                        try:
                            errors = watch_errors(page, allow_http=key == "library")
                            if key == "library":
                                def unavailable(route):
                                    route.fulfill(status=503, json={"detail": "演练音色列表暂不可用"})
                                endpoint = self.origin + "/api/gateway/voices"
                                page.route(endpoint, unavailable)
                                open_audio(page, self.origin, self.models["vox"])
                                expect(page.get_by_text(re.compile("读取我的音色失败")).first).to_be_visible(timeout=3000)
                                self.assertFalse(page.get_by_text(re.compile("^还没有音色")).count())
                                page.unroute(endpoint, unavailable)
                                with page.expect_response(lambda r: r.url == endpoint) as recovered:
                                    page.get_by_role("button", name=re.compile("重试")).first.click()
                                self.assertTrue(recovered.value.ok)
                                select_label(choice(page), REFERENCE)
                                expect(page.get_by_text(re.compile("读取我的音色失败"))).to_have_count(0)
                            else:
                                open_audio(page, self.origin, self.models[key])
                                selector = choice(page)
                                expect(selector).to_be_visible(timeout=2000)
                                if key == "vox":
                                    for label in ("温柔女声", "沉稳男声", "活力旁白"):
                                        select_label(selector, re.compile("^" + label + "$"))
                                        self.assertTrue(page.get_by_role("textbox", name="音色设计", exact=True).input_value())
                                else:
                                    official = KOKORO if key == "kokoro" else QWEN
                                    values = selector.locator("option").evaluate_all("(opts) => opts.map(o => o.value)")
                                    if key == "kokoro":
                                        candidates = [v for v in values if v not in {"", "custom"}]
                                    else:
                                        candidates = [v for v in values if v and not v.startswith("saved:")]
                                    self.assertCountEqual(candidates, official)
                                    for value in sorted(official):
                                        selector.select_option(value=value)
                                        expect(selector).to_have_value(value)
                            check_layout(page)
                            self.assertEqual(errors, [])
                        finally:
                            page.close()
            finally:
                context.close()

    def test_requests_and_replay(self):
        for width in (1440, 390):
            context = login(self.browser, width, self.origin, self.password)
            page = context.new_page()
            page.set_default_timeout(4500)
            errors = watch_errors(page, allow_http=True)  # F5 兼容请求会得到尚未部署的 HTTP 错误。
            failures = []
            page.on("response", lambda response: failures.append((response.request.method, response.url.split("?")[0]))
                    if response.status >= 400 else None)
            successes = []
            page.on("response", lambda response: successes.append(response.url.rsplit("/", 1)[-1])
                    if response.ok and "/v1/audio/" in response.url else None)
            try:
                open_audio(page, self.origin, self.models["vox"])
                # 后续会手输未部署的兼容模型，此处显式改用通用演练密钥。
                expect(page.get_by_title("已自动匹配当前模型的专属密钥", exact=True)).to_be_visible()
                page.get_by_role("button", name="换", exact=True).click()
                page.get_by_role("button", name="清除", exact=True).click()
                issue_key(page)
                for key, check in (("设计与归档", self.design), ("固定与混合音色", self.fixed),
                                   ("录音与训练", self.personal), ("音乐与转写", self.music_asr),
                                   ("兼容默认音色", self.compat_default)):
                    with self.subTest(width=width, flow=key):
                        check(page, width)
                        check_layout(page)
                        self.assertEqual(errors, [])
                        expected = [("POST", self.origin + "/v1/audio/speech")] if key == "兼容默认音色" else []
                        self.assertEqual(failures, expected)
                self.assertEqual(successes.count("speech"), 21)
                self.assertEqual(successes.count("transcriptions"), 2)
            finally:
                context.close()

    def test_omni_attribute_choices(self):
        fields = {"性别": "female", "年龄": "middle-aged", "音调": "low pitch", "说话方式": "whisper"}
        for width in (1440, 390):
            with self.subTest(width=width):
                context = login(self.browser, width, self.origin, self.password)
                try:
                    page = context.new_page()
                    page.set_default_timeout(4500)
                    errors = watch_errors(page)
                    model = self.models["omni"]
                    open_audio(page, self.origin, model)
                    expect(page.get_by_title("已自动匹配当前模型的专属密钥", exact=True)).to_be_visible()
                    expect(page.get_by_role("button", name="签发", exact=True)).to_have_count(0)
                    select_label(choice(page), "组合声音属性")
                    expect(page.get_by_role("textbox", name="音色设计", exact=True)).to_have_count(0)
                    accent = page.get_by_role("combobox", name="口音或方言", exact=True)
                    for label, value in fields.items():
                        select = page.get_by_role("combobox", name=label, exact=True)
                        expect(select).to_have_value("")
                        select.select_option(value=value)
                    for dialect in ("british accent", "四川话"):
                        accent.select_option(value=dialect)
                        text = f"组合属性{width}{dialect}"
                        description = ", ".join([*fields.values(), dialect])
                        generate(page, model, text, voice=description)
                        self.model(page, "qwen")
                        replay(page, text, model)
                        for label, value in fields.items():
                            expect(page.get_by_role("combobox", name=label, exact=True)).to_have_value(value)
                        expect(accent).to_have_value(dialect)
                    select_label(choice(page), re.compile("默认"))
                    expect(accent).to_have_count(0)
                    generate(page, model, "属性清除后恢复模型默认")
                    select_label(choice(page), "组合声音属性")
                    for label in [*fields, "口音或方言"]:
                        expect(page.get_by_role("combobox", name=label, exact=True)).to_have_value("")
                    check_layout(page)
                    self.assertEqual(errors, [])
                finally:
                    context.close()

    def model(self, page, key):
        if key not in {"asr", "sense"} and page.get_by_role("tab", name=re.compile("^转写"), selected=True).count():
            page.get_by_role("tab", name=re.compile("^音频")).click()
        pick = page.get_by_label("选择在线模型")
        pick.select_option(self.models[key])
        expect(pick).to_have_value(self.models[key])
        return self.models[key]

    def design(self, page, width):
        select = choice(page)
        editor = page.get_by_role("textbox", name="音色设计", exact=True)
        for key in ("vox", "design", "omni"):
            model = self.model(page, key)
            select_label(select, "青年女声" if key == "omni" else "温柔女声")
            self.assertTrue(editor.input_value().strip())
            desc = "female, middle-aged, low pitch" if key == "omni" else f"语气自然，停顿清晰，风格{width}"
            editor.fill(desc)
            text = f"朗读与归档测试{width}{key}"
            expected = f"({desc}){text}" if key == "vox" else text
            expected_voice = None if key == "vox" else desc
            generate(page, model, text, expected, expected_voice, desc if key == "vox" else None)
            self.model(page, "kokoro")
            expect(editor).to_have_count(0)
            replay(page, text, model)
            expect(editor).to_have_value(desc)
            generate(page, model, text, expected, expected_voice)
            page.get_by_role("button", name="恢复默认中性").click()
            expect(select.locator("option:checked")).to_contain_text("默认")
            generate(page, model, "使用默认声音" + key)

    def fixed(self, page, width):
        selector = choice(page)
        for key, voice in (("qwen", "Sohee"), ("kokoro", "pm_santa")):
            model = self.model(page, key)
            selector.select_option(value=voice)
            text = f"固定音色{width}{key}"
            generate(page, model, text, voice=voice)
            selector.select_option(index=0)
            replay(page, text, model)
            expect(selector).to_have_value(voice)
        select_label(selector, "自定义或混合音色")
        custom = page.get_by_role("textbox", name="自定义或混合音色", exact=True)
        mixed = "af_heart,zf_xiaobei"
        custom.fill(mixed)
        text = f"混合音色{width}"
        generate(page, model, text, voice=mixed)
        selector.select_option(value="af_alloy")
        replay(page, text, model)
        expect(custom).to_have_value(mixed)

    def personal(self, page, width):
        selector = choice(page)
        editor = page.get_by_role("textbox", name="音色设计", exact=True)
        for key, family, has_reference in (("vox", "voxcpm2", True), ("omni", "omnivoice", True),
                                           ("design", "qwen3tts", False), ("qwen", "qwen3tts", False),
                                           ("clone", "", True), ("kokoro", "", False)):
            model = self.model(page, key)
            expect(selector).to_be_visible()
            for expected in ([REFERENCE] if has_reference else []) + ([TRAINED[family]] if family else []):
                value = select_label(selector, expected)
                if expected == REFERENCE:
                    expect(editor).to_have_count(0)
                text = f"个人音色{width}{key}{expected}"
                generate(page, model, text, voice=expected)
                selector.select_option(index=0)
                replay(page, text, model)
                expect(selector).to_have_value(value)
            for other_family, name in TRAINED.items():
                if family != other_family:
                    expect(selector.locator("option").filter(has_text=name)).to_have_count(0)
            if not has_reference:
                expect(selector.locator("option").filter(has_text=REFERENCE)).to_have_count(0)
        # 从可克隆模型切到同样支持录音的模型，不能悄悄带入上一模型的选择。
        self.model(page, "vox")
        select_label(selector, REFERENCE)
        model = self.model(page, "omni")
        generate(page, model, "换模型后用默认音色")

    def music_asr(self, page, width):
        model = self.model(page, "music")
        selector = page.get_by_role("combobox", name="人声与曲风", exact=True)
        expect(selector).to_be_visible()
        expect(choice(page)).to_have_count(0)
        option = selector.locator("optgroup option").first
        selected = option.get_attribute("value")
        selector.select_option(value=selected)
        editor = page.get_by_role("textbox", name="人声与曲风描述", exact=True)
        preset = editor.input_value().strip()
        self.assertTrue(preset)
        text = f"[verse]这是一段歌曲{width}"
        generate(page, model, text, voice=preset)
        selector.select_option(index=0)
        replay(page, text, model)
        expect(editor).to_have_value(preset)
        for key in ("asr", "sense"):
            self.model(page, key)
            expect(page.get_by_text("点击选择或将音频拖拽至此")).to_be_visible()
            expect(choice(page)).to_have_count(0)
            expect(selector).to_have_count(0)
            page.locator('input[type=file]').set_input_files({"name": "演练.wav", "mimeType": "audio/wav", "buffer": reference_wav()})
            with page.expect_response(lambda r: r.url.endswith("/v1/audio/transcriptions")) as transcribed:
                page.get_by_role("button", name="立即开始语音转写").click()
            self.assertTrue(transcribed.value.ok)
            expect(page.get_by_text("演练转写（未调用真实模型）")).to_be_visible()

    def compat_default(self, page, width):
        self.model(page, "vox")
        page.get_by_role("button", name="手输", exact=True).click()
        page.get_by_label("当前测试模型标识").fill("SWivid/F5-TTS")
        selector = choice(page)
        expect(selector.locator("option")).to_have_count(1)
        expect(selector.locator("option")).to_contain_text("默认")
        text = f"兼容模型默认声音{width}"
        page.get_by_placeholder(re.compile("^输入需要朗读的台词")).fill(text)
        with page.expect_response(lambda r: r.url.endswith("/v1/audio/speech")) as attempted:
            page.get_by_role("button", name="立即合成并试听音频").click()
        self.assertEqual(attempted.value.request.post_data_json, {"model": "SWivid/F5-TTS", "input": text})
        self.assertGreaterEqual(attempted.value.status, 400)  # 该兼容模型不在 54 款预置配方内，本轮未部署。


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
