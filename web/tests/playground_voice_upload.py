"""在独立演练库中用合成 WAV 验证「我的音色」换件、迟到解码和实际保存。"""

import base64
import io
import re
import sys
import unittest
import wave
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation
from playground_audio_archive import SPEECH, models_fixture
from playground_transcription_selection import silent_wav
from playground_voice_choices import open_audio


# 只延迟第一份真实解码的回执。等其上下文关闭后再检查，避免以固定等待时间推断先后顺序。
DELAY_FIRST = """
() => {
  const decode = AudioContext.prototype.decodeAudioData;
  const close = AudioContext.prototype.close;
  let first;
  AudioContext.prototype.decodeAudioData = async function(bytes) {
    if (first) return decode.call(this, bytes);
    first = this;
    const result = await decode.call(this, bytes);
    await new Promise(resolve => {
      window.releaseDecode = resolve;
      document.documentElement.dataset.decode = "held";
    });
    return result;
  };
  AudioContext.prototype.close = function() {
    if (this === first) document.documentElement.dataset.decode = "finished";
    return close.call(this);
  };
}
"""


def choose(picker, seconds):
    # 两份录音使用同一文件名，以时长区分内容。
    picker.set_input_files({"name": "sample.wav", "mimeType": "audio/wav",
                            "buffer": silent_wav(seconds * 16000) if seconds else b"invalid"})


class PlaygroundVoiceUploadTest(unittest.TestCase):
    def test_current_upload_owns_preview_and_save(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("过短", "格式无效", "超过上限", "迟到解码", "保存后清空"):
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
        page.set_default_timeout(6000)
        items = models_fixture()
        page.route(origin + "/api/recipes/deployments*", lambda r: r.fulfill(json={"items": items, "total": len(items)}))
        open_audio(page, origin, SPEECH[1])
        page.get_by_role("button", name="管理音色", exact=True).click()
        dialog = page.get_by_role("dialog", name="我的音色", exact=True)
        name = f"演练{width}{case}"
        dialog.get_by_placeholder("例如：我的声音").fill(name)
        picker = dialog.locator("input[type=file]")
        save = dialog.get_by_role("button", name="保存音色", exact=True)
        ready = dialog.get_by_text(re.compile("^已就绪"))
        preview = dialog.locator("audio")
        if case in ("过短", "格式无效", "超过上限"):
            choose(picker, 4)
            expect(save).to_be_enabled()
            if case == "超过上限":
                picker.evaluate("""el => {
                  const transfer = new DataTransfer();
                  transfer.items.add(new File([new Uint8Array(50 * 1024 * 1024 + 1)], "large.wav"));
                  el.files = transfer.files;
                  el.dispatchEvent(new Event("change", { bubbles: true }));
                }""")
            else:
                choose(picker, 1 if case == "过短" else 0)
            notice = {"过短": "录音太短", "格式无效": "无法读取该录音", "超过上限": "文件过大"}[case]
            page.get_by_text(notice, exact=True).first.wait_for()
            self.assertTrue(save.is_disabled(), "无效换件后仍可将上次录音保存")
            self.assertEqual((ready.count(), preview.count()), (0, 0), "旧录音仍显示为就绪")
            return

        if case == "迟到解码":
            page.evaluate(DELAY_FIRST)
            choose(picker, 4)
            expect(page.locator("html")).to_have_attribute("data-decode", "held")
        choose(picker, 6)
        expect(ready).to_contain_text("已就绪 6 秒")
        if case == "迟到解码":
            page.evaluate("releaseDecode()")
            expect(page.locator("html")).to_have_attribute("data-decode", "finished")

        endpoint = "/api/gateway/voices"
        with page.expect_response(lambda r: r.url == origin + endpoint and r.request.method == "POST") as event:
            save.click()
        response = event.value
        self.assertEqual(response.status, 201)
        profile = response.json()
        self.assertEqual(profile["name"], name)
        readback = api.get(f"{endpoint}/{profile['id']}/audio", headers=headers)
        self.assertTrue(readback.ok)
        encoded = readback.json()["audio_b64"]
        self.assertTrue(encoded == response.request.post_data_json["audio_b64"], "保存回读与上传的 WAV 不一致")
        with wave.open(io.BytesIO(base64.b64decode(encoded)), "rb") as wav:
            self.assertEqual((wav.getframerate(), wav.getnchannels(), wav.getsampwidth()), (24000, 1, 2))
            self.assertAlmostEqual(wav.getnframes() / wav.getframerate(), 6, places=3,
                                   msg="实际保存的录音与最后选择的文件不符")
        dialog.get_by_text(name, exact=True).wait_for()
        self.assertEqual((ready.count(), preview.count()), (0, 0), "保存成功后仍显示旧录音已就绪")
        self.assertTrue(save.is_disabled())


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
