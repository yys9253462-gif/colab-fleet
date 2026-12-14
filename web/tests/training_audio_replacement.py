"""在本地演练训练页选择合成 WAV，核对预览、表单状态和实际提交的音频。"""

import base64
import io
import sys
import unittest
import wave
from contextlib import contextmanager

from playwright.sync_api import expect

from browser_simulation import login, simulation


def wav_file(seconds):
    buf = io.BytesIO()
    with wave.open(buf, "wb") as wav:
        wav.setparams((1, 1, 8000, 0, "NONE", ""))
        wav.writeframes(b"\x80" * (8000 * seconds))
    return dict(name=f"{seconds}s.wav", mimeType="audio/wav", buffer=buf.getvalue())


@contextmanager
def training_form(browser, origin, password, width):
    context = login(browser, width, origin, password)
    try:
        page = context.new_page()
        errors = []
        page.on("pageerror", lambda exc: errors.append(str(exc)))
        page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
        page.route(origin + "/api/pool/nodes", lambda r: r.fulfill(json={
            "items": [dict(id="test-node", name="演练显卡", gpu_type="T4", status="running")]
        }))
        page.route(origin + "/api/recipes/deployments?status=active&limit=200", lambda r: r.fulfill(json={
            "items": [dict(node_id="test-node", model_name="VoxCPM2", status="running")]
        }))
        page.goto(origin + "/#/training")
        page.get_by_placeholder("例如：我的声音").fill("演练录音")
        expect(page.get_by_label("在哪张卡上训练", exact=True)).to_have_value("test-node")
        yield page
        assert not errors, errors
        assert page.evaluate("document.documentElement.scrollWidth <= innerWidth")
    finally:
        context.close()


class TrainingAudioReplacementTest(unittest.TestCase):
    def test_invalid_new_file_clears_previous_preview_and_upload(self):
        with simulation(BINARY) as (origin, password, browser, _, _, _):
            for width in (1440, 390):
                with training_form(browser, origin, password, width) as page:
                    picker = page.locator('input[type="file"]')
                    upload = page.get_by_role("button", name="上传并整理录音")
                    for invalid in ("录音太短", "无法读取该录音", "文件过大"):
                        with self.subTest(width=width, invalid=invalid):
                            picker.set_input_files(wav_file(61))
                            expect(page.get_by_text("已就绪 1 分 1 秒")).to_be_visible()
                            expect(upload).to_be_enabled()
                            if invalid == "录音太短":
                                picker.set_input_files(wav_file(1))
                            elif invalid == "无法读取该录音":
                                picker.set_input_files(dict(name="bad.wav", mimeType="audio/wav", buffer=b"bad"))
                            else:
                                # 仅文件大小影响此分支，模拟浏览器报告的字节数，无需分配 301 MB。
                                picker.evaluate("""input => {
                                  const file = new File(["size"], "large.wav");
                                  Object.defineProperty(file, "size", {value: 301 * 1024 * 1024});
                                  const files = new DataTransfer();
                                  files.items.add(file);
                                  input.files = files.files;
                                  input.dispatchEvent(new Event("change", {bubbles: true}));
                                }""")
                            expect(page.get_by_test_id("nexus-toast-stack")).to_contain_text(invalid)
                            self.assertEqual((upload.is_disabled(), page.locator("audio").count()), (True, 0))

    def test_last_selection_wins_when_previous_decode_finishes_late(self):
        with simulation(BINARY) as (origin, password, browser, _, _, _):
            for width in (1440, 390):
                with self.subTest(width=width), training_form(browser, origin, password, width) as page:
                    # 只控制第二段解码的回执顺序；三段 WAV 均由真实 Web Audio 解码和重采样。
                    page.evaluate("""() => {
                      const decode = AudioContext.prototype.decodeAudioData;
                      const close = AudioContext.prototype.close;
                      window.closedConversions = 0;
                      AudioContext.prototype.decodeAudioData = async function(data) {
                        const pcm = await decode.call(this, data);
                        if (Math.round(pcm.duration) === 62)
                          await new Promise(resolve => {
                            window.releaseDecode = resolve;
                            document.documentElement.dataset.decodeHeld = "yes";
                          });
                        return pcm;
                      };
                      AudioContext.prototype.close = function() {
                        window.closedConversions++;
                        document.documentElement.dataset.decoded = String(window.closedConversions);
                        return close.call(this);
                      };
                    }""")
                    picker = page.locator('input[type="file"]')
                    upload = page.get_by_role("button", name="上传并整理录音")
                    picker.set_input_files(wav_file(61))
                    expect(upload).to_be_enabled()
                    picker.set_input_files(wav_file(62))
                    expect(page.locator("html")).to_have_attribute("data-decode-held", "yes")
                    pending = (upload.is_disabled(), page.locator("audio").count())
                    picker.set_input_files(wav_file(63))
                    expect(page.get_by_text("已就绪 1 分 3 秒")).to_be_visible()
                    page.evaluate("window.releaseDecode()")
                    expect(page.locator("html")).to_have_attribute("data-decoded", "3")

                    result = {}

                    def jobs(route):
                        if route.request.method == "POST":
                            body = route.request.post_data_json
                            with wave.open(io.BytesIO(base64.b64decode(body["audio_b64"]))) as wav:
                                result["seconds"] = wav.getnframes() / wav.getframerate()
                            route.fulfill(json={"id": "test-job"})
                        else:
                            route.fulfill(json={"items": []})

                    page.route(origin + "/api/training/jobs", jobs)
                    page.route(origin + "/api/training/jobs/test-job", lambda r: r.fulfill(json={
                        "id": "test-job", "name": "演练录音", "status": "preparing"
                    }))
                    with page.expect_response(lambda r: r.request.method == "POST" and r.url.endswith("/api/training/jobs")):
                        upload.click()
                    self.assertEqual((pending, result["seconds"]), ((True, 0), 63))

    def test_microphone_replaces_uploaded_file(self):
        with simulation(BINARY) as (origin, password, browser, _, _, _):
            for width in (1440, 390):
                with self.subTest(width=width), training_form(browser, origin, password, width) as page:
                    # 合成输入只进入本地浏览器的 MediaRecorder，不访问实体麦克风。
                    page.evaluate("""() => {
                      navigator.mediaDevices.getUserMedia = async () => {
                        await new Promise(resolve => { window.allowMic = resolve; });
                        const ctx = new AudioContext();
                        const output = ctx.createMediaStreamDestination();
                        const tone = ctx.createOscillator();
                        tone.connect(output);
                        tone.start();
                        return output.stream;
                      };
                    }""")
                    picker = page.locator('input[type="file"]')
                    upload = page.get_by_role("button", name="上传并整理录音")
                    picker.set_input_files(wav_file(61))
                    expect(upload).to_be_enabled()
                    page.get_by_role("button", name="现场录音").click()
                    blocked_while_asking = upload.is_disabled()
                    page.evaluate("window.allowMic()")
                    expect(page.get_by_role("button", name="停止录音")).to_be_visible()
                    self.assertEqual((blocked_while_asking, upload.is_disabled(), page.locator("audio").count()),
                                     (True, True, 0))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
