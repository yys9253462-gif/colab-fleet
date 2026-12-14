"""在演练训练页试听可辨别的合成 WAV；控制正文交付顺序，继续使用浏览器原生播放器。"""

import base64
import json
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from browser_simulation import isolated_training, login
from training_audio_replacement import wav_file


WATCH_AUDIO = """
() => {
  const probe = window.audioProbe = { sizes: new Map(), starts: [], players: [], urls: new Set(), holdNext: false };
  const create = URL.createObjectURL.bind(URL);
  URL.createObjectURL = blob => {
    const url = create(blob);
    if (blob.type === 'audio/wav') { probe.sizes.set(url, blob.size); probe.urls.add(url); }
    return url;
  };
  const revoke = URL.revokeObjectURL.bind(URL);
  URL.revokeObjectURL = url => { probe.urls.delete(url); revoke(url); };
  const play = HTMLMediaElement.prototype.play;
  HTMLMediaElement.prototype.play = function() {
    if (probe.sizes.has(this.src)) {
      this.muted = true;
      probe.starts.push(probe.sizes.get(this.src));
      document.documentElement.dataset.segmentSize = String(probe.sizes.get(this.src));
      probe.players.push(this);
    }
    return play.call(this);
  };
  const text = Response.prototype.text;
  Response.prototype.text = async function() {
    const result = await text.call(this);
    if (probe.holdNext && this.url.endsWith('/audio')) {
      probe.holdNext = false;
      await new Promise(resolve => {
        probe.release = resolve;
        document.documentElement.dataset.heldSegment = 'yes';
      });
    }
    return result;
  };
}
"""


class TrainingSegmentPlaybackTest(unittest.TestCase):
    def test_latest_selection_owns_playback(self):
        samples = [wav_file(seconds)["buffer"] for seconds in (8, 12)]
        with isolated_training(BINARY) as (origin, password, browser, _, _, data):
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                for job in ("甲", "乙"):
                    segments = [dict(idx=i, text=f"{job}第{i + 1}句", enabled=True, start=3*i, end=3*i+3) for i in range(2)]
                    db.execute("""INSERT INTO training_jobs(id,name,node_id,status,segments_json,created_at,updated_at)
                                  VALUES(?,?,?,'review',?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""",
                               ("train-aaaaaaaaaaaa" if job == "甲" else "train-bbbbbbbbbbbb",
                                job + "校对稿", "演练节点", json.dumps(segments)))
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("换句", "加载时暂停", "跨任务同句号", "旧请求失败", "旧播放器结束", "自然结束", "离开页面"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check(page, origin, samples, case)
                            finally:
                                page.close()
                finally:
                    context.close()
        self.assertFalse(Path(data).exists(), "演练服务退出后临时目录仍存在")

    def check(self, page, origin, samples, case):
        def segment(route):
            first = "/train-aaaaaaaaaaaa/segments/0/" in route.request.url
            if first and case == "旧请求失败":
                route.fulfill(status=503, json={"detail": "旧句暂不可用"})
            else:
                route.fulfill(json={"audio_b64": base64.b64encode(samples[0 if first else 1]).decode("ascii")})

        page.route("**/api/training/jobs/*/segments/*/audio", segment)
        page.goto(origin + "/#/training")
        page.evaluate(WATCH_AUDIO)
        errors = []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)

        def select(job):
            page.get_by_role("button", name=re.compile(job + "校对稿")).click()
            page.get_by_role("heading", name=job + "校对稿", exact=True).wait_for(timeout=4000)

        def button(i):
            return page.locator('input[title="取消勾选则不参与训练"]').nth(i).locator("..").get_by_role("button")

        def wait_play(sample):
            page.locator(f'html[data-segment-size="{len(sample)}"]').wait_for(state="attached", timeout=4000)
            page.evaluate("""async () => {
              const p = audioProbe.players.at(-1);
              if (!p) throw Error("未创建播放器");
              if (p.readyState < 3 || p.paused) await new Promise((ok, fail) => {
                p.addEventListener('playing', ok, {once:true});
                setTimeout(() => fail(Error("原生播放未开始")), 2500);
              });
            }""")

        def finish_delivery():
            page.evaluate("""async () => {
              audioProbe.release();
              await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
            }""")

        def snapshot():
            return page.evaluate("() => [audioProbe.starts, audioProbe.urls.size]")

        select("甲")
        idle_icon = button(1).locator("svg").inner_html()
        delayed = case not in ("旧播放器结束", "自然结束")
        if delayed:
            page.evaluate("audioProbe.holdNext = true")
        button(0).click()
        if delayed:
            page.locator('html[data-held-segment="yes"]').wait_for(state="attached", timeout=4000)
        else:
            wait_play(samples[0])

        if case in ("换句", "旧请求失败", "旧播放器结束"):
            if case == "旧播放器结束":
                page.evaluate("audioProbe.oldEnded = audioProbe.players[0].onended")
            button(1).click()
            wait_play(samples[1])
            if delayed:
                finish_delivery()
            else:
                page.evaluate("""() => {
                  const first = audioProbe.players[0];
                  if (audioProbe.oldEnded) audioProbe.oldEnded.call(first, new Event('ended'));
                }""")
            expected = [len(samples[1])] if delayed else [len(samples[0]), len(samples[1])]
            self.assertEqual(snapshot(), [expected, 1], "晚到的音频不得替代新句或占用多余 URL")
            self.assertNotEqual(button(1).locator("svg").inner_html(), idle_icon, "旧回执清除了新句的播放状态")
            self.assertFalse(page.get_by_test_id("nexus-toast-stack").get_by_text("试听失败", exact=True).is_visible())
            button(1).click()
            self.assertEqual(snapshot()[1], 0, "停止试听后仍保留音频 URL")
        elif case == "加载时暂停":
            button(0).click()
            finish_delivery()
            self.assertEqual(snapshot(), [[], 0], "暂停后旧句仍自动开始播放")
        elif case == "跨任务同句号":
            select("乙")
            button(0).click()
            finish_delivery()
            self.assertEqual(snapshot(), [[len(samples[1])], 1], "切换任务后相同句号串用了原任务")
            select("甲")
            self.assertTrue(page.evaluate("audioProbe.players.at(-1).paused"))
            self.assertEqual(snapshot()[1], 0)
        elif case == "自然结束":
            page.evaluate("""() => new Promise((resolve, reject) => {
              const p = audioProbe.players[0];
              p.addEventListener('ended', resolve, {once:true});
              p.currentTime = p.duration - 0.02;
              setTimeout(() => reject(Error("未收到原生播放结束事件")), 3000);
            })""")
            self.assertEqual(snapshot(), [[len(samples[0])], 0], "自然结束后音频 URL 未释放")
        else:
            page.goto(origin + "/#/accounts")
            page.get_by_role("heading", name="甲校对稿", exact=True).wait_for(state="hidden")
            finish_delivery()
            self.assertEqual(snapshot(), [[], 0], "离开训练页后仍然播放或分配音频 URL")
        self.assertFalse([e for e in errors if not e.startswith("Failed to load resource: the server responded with a status of 503")])
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
