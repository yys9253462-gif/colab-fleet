"""用无语音的合成 WAV 验证选择、移除、取消和迟到转写回执的归属。"""
import io
import sys
import unittest
import wave
from email import policy
from email.parser import BytesParser
from pathlib import Path
from urllib.parse import quote

from browser_simulation import login, simulation
from playground_audio_archive import ASR, models_fixture


def silent_wav(frames):
    out = io.BytesIO()
    with wave.open(out, "wb") as audio:
        audio.setparams((1, 2, 16000, 0, "NONE", "not compressed"))
        audio.writeframes(b"\0\0" * frames)
    return out.getvalue()


GATE = """
() => {
  window.asrReplies = [];
  const read = Response.prototype.text;
  Response.prototype.text = async function() {
    const result = await read.call(this);
    // modelFetch 包装响应流后只保留响应头和状态，使用仅由本测试的转写路由写入的标记。
    if (this.headers.get('X-Test-Reply') === 'transcription') {
      await new Promise(done => {
        asrReplies.push(done);
        document.documentElement.dataset.asrReplies = String(asrReplies.length);
      });
    }
    return result;
  };
  Object.defineProperty(navigator.clipboard, 'writeText', {
    value: async text => { window.copiedTranscript = text; }
  });
}
"""


class TranscriptionSelectionTest(unittest.TestCase):
    def test_current_recording_owns_result(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("换件成功", "换件错误", "移除成功", "移除错误", "空文件", "同名替换",
                                 "拖放重发", "取消后重发", "取消后再取消", "错误后重试", "错误后空件", "只改模型语言"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check(page, origin, api, headers, width, case)
                            finally:
                                page.close()
                finally:
                    context.close()
        self.assertFalse(Path(data).exists())

    def check(self, page, origin, api, headers, width, case):
        page.set_default_timeout(5000)
        records_path = "/api/gateway/playground/tasks"
        attempts, archived, errors = [], [], []
        samples = [silent_wav(800), silent_wav(1600)]
        names = [f"{width}-{case}-{i}.wav" for i in ("甲", "乙")]
        if case == "同名替换":
            names[1] = names[0]
        script = "sessionStorage.setItem('nexus_v2_playground_session_api_key','local-fixture-only')"
        page.add_init_script(script)
        items = models_fixture()
        page.route(origin + "/api/recipes/deployments*", lambda r: r.fulfill(json={"items": items, "total": len(items)}))
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)
        page.on("request", lambda r: archived.append(r.post_data_json) if r.method == "POST"
                and r.url.endswith(records_path) else None)

        def respond(route):
            content_type = route.request.headers["content-type"]
            form = BytesParser(policy=policy.default).parsebytes(
                b"Content-Type: " + content_type.encode("ascii") + b"\r\n\r\n" + route.request.post_data_buffer)
            part = next(p for p in form.iter_parts() if p.get_param("name", header="content-disposition") == "file")
            attempts.append(part.get_payload(decode=True))
            index = len(attempts)
            bad = index == 1 and case in ("换件错误", "移除错误", "取消后再取消", "错误后重试", "错误后空件")
            route.fulfill(status=502 if bad else 200,
                          json={"detail": "演练连接中断"} if bad else {"text": f"合成文稿{index}"},
                          headers={"X-Nexus-Mode": "simulation", "X-Nexus-Node-Id": "asr-fixture",
                                   "X-Test-Reply": "transcription"})

        page.route(origin + "/v1/audio/transcriptions", respond)
        page.goto(origin + "/#/playground?tab=transcription&model=" + quote(ASR[0], safe=""))
        page.evaluate(GATE)
        picker = page.locator("main input[type=file]")
        send = page.get_by_role("button", name="立即开始语音转写", exact=True)
        cancel = page.get_by_role("button", name="取消", exact=True)
        copy = page.get_by_role("button", name="复制转写文稿", exact=True)
        alert = page.get_by_text("上传录音文件（最大 32 MiB）", exact=True).locator("../..").get_by_role("alert")
        lang = page.get_by_placeholder("例如 zh 或 en，留空自动识别语种")
        lang.fill("zh")

        def choose(i):
            picker.set_input_files({"name": names[i], "mimeType": "audio/wav", "buffer": samples[i]})
            page.get_by_title(names[i], exact=True).wait_for()

        def run(n):
            send.click()
            page.locator(f'html[data-asr-replies="{n}"]').wait_for(state="attached")

        def release(i):
            page.evaluate("""async i => {
              asrReplies[i]();
              await new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)));
            }""", i)

        choose(0)
        run(1)
        final_idx, final_name = 1, names[1]
        if case == "只改模型语言":
            page.get_by_label("选择在线模型").select_option(ASR[1])
            lang.fill("en")
            final_idx, final_name = 0, names[0]
        else:
            if case.startswith("移除"):
                page.get_by_title("移除已选音频").click()
            elif case == "空文件":
                picker.set_input_files({"name": "空.wav", "mimeType": "audio/wav", "buffer": b""})
            elif case.startswith("取消后"):
                cancel.click()
                final_name = names[0]
                run(2)
            elif case == "拖放重发":
                transfer = page.evaluate_handle("""([name, data]) => {
                    const transfer = new DataTransfer();
                    transfer.items.add(new File([new Uint8Array(data)], name, {type:'audio/wav'}));
                    return transfer;
                }""", [names[1], list(samples[1])])
                try:
                    picker.locator("..").dispatch_event("drop", {"dataTransfer": transfer})
                finally:
                    transfer.dispose()
                self.assertTrue(send.is_visible() and send.is_enabled(), "拖换录音后旧请求仍占用转写按钮")
                run(2)
            elif not case.startswith("错误后"):
                choose(1)
            release(0)
            if case.startswith("错误后"):
                page.get_by_role("alert").wait_for()
                self.assertTrue(page.get_by_role("button", name="一键重试").is_visible(), "本次转写失败未给出重试")
                final_name = names[0]
                if case == "错误后空件":
                    picker.set_input_files({"name": "空.wav", "mimeType": "audio/wav", "buffer": b""})
                    page.get_by_text("录音文件为空，请重新选择。", exact=True).wait_for()
                    self.assertFalse(page.get_by_role("button", name="一键重试").is_visible(), "新文件校验错误仍显示上一请求的重试操作")
            else:
                self.assertFalse(copy.is_visible(), "已换选、取消或移除录音，旧文稿仍可复制")
                if case != "空文件":
                    self.assertFalse(alert.is_visible(), "旧请求报错显示在了新录音上")
                self.assertEqual(len(archived), 0, "已放弃的录音仍被归档")
            if case in ("取消后重发", "取消后再取消", "拖放重发"):
                self.assertTrue(cancel.is_visible(), "旧回执结束了新请求的等待状态")
            if case == "取消后再取消":
                cancel.click()
                release(1)
                self.assertFalse(copy.is_visible())
                final_idx = None
            elif case.startswith("移除") or case in ("空文件", "错误后空件"):
                self.assertTrue(send.is_disabled())
                if case == "空文件":
                    self.assertTrue(page.get_by_text("录音文件为空，请重新选择。", exact=True).is_visible())
                final_idx = None
            elif case not in ("取消后重发", "拖放重发"):
                if case == "错误后重试":
                    page.get_by_role("button", name="一键重试").click()
                    page.locator('html[data-asr-replies="2"]').wait_for(state="attached")
                else:
                    run(2)
        if final_idx is not None:
            with page.expect_response(lambda r: r.url.endswith(records_path) and r.request.method == "POST") as saved:
                release(final_idx)
            self.assertTrue(saved.value.ok)
            self.assertEqual(len(archived), 1)
            task = archived[0]
            expected = f"合成文稿{final_idx + 1}"
            self.assertEqual((task["prompt"], task["model"], task["node_id"], task["params"]["language"]),
                             (final_name, ASR[0], "asr-fixture", "zh"))
            self.assertTrue(task["output_text"].endswith(expected))
            copy.click()
            self.assertEqual(page.evaluate("window.copiedTranscript"), expected)
            same_file = case in ("只改模型语言", "错误后重试", "取消后重发")
            self.assertTrue(attempts[-1] == samples[0 if same_file else 1], "实际提交的 WAV 字节不属于所选录音")
        else:
            self.assertFalse(archived)
        records = api.get(records_path + "?limit=200", headers=headers).json()["items"] or []
        self.assertEqual(len([t for t in records if t["prompt"] in names]), len(archived))
        self.assertFalse([e for e in errors if "the server responded with a status of 502" not in e])
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
