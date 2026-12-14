"""用临时训练任务核对校对草稿。开始训练与云盘请求只在浏览器回环拦截。"""
import json
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path
from urllib.parse import urlsplit

from browser_simulation import isolated_training, login


KEYS = {"甲": "train-000000000501", "乙": "train-000000000502"}
STAMP = "2026-01-01T00:01:00Z"


def segments(label):
    return [dict(idx=i, start=i * 6, end=(i + 1) * 6, text=f"{label}原句{i}", enabled=True)
            for i in range(12)]


def reset_fixture(data):
    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as conn, conn:
        for label, key in KEYS.items():
            conn.execute("DELETE FROM training_jobs WHERE id = ?", (key,))
            conn.execute("""INSERT INTO training_jobs
                (id, name, model, node_id, source_seconds, status, segments_json, created_at, updated_at)
                VALUES (?, ?, ?, ?, 72, 'review', ?, ?, ?)""",
                (key, label + "合成草稿", "voxcpm2" if label == "甲" else "qwen3tts",
                 "node-" + ("a" if label == "甲" else "b"), json.dumps(segments(label)), STAMP, STAMP))


class TrainingReviewDraftsTest(unittest.TestCase):
    def test_drafts_belong_to_current_source(self):
        with isolated_training(BINARY) as (origin, password, browser, _, _, data):
            cases = ("独立草稿与失败重试", "同代刷新与离页", "云盘重核", "原任务重新切句", "新录音同文", "等待新版详情",
                     "后台结束", "后台移除", "开始成功后切换")
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in cases:
                        with self.subTest(width=width, case=case):
                            reset_fixture(data)
                            page = context.new_page()
                            try:
                                self.check(page, origin, data, case)
                            finally:
                                page.close()
                finally:
                    context.close()
        self.assertFalse(Path(data).exists())

    def check(self, page, origin, data, case):
        page.set_default_timeout(4000)
        starts, pending, drive_reads, errors = [], [], [], []
        delay_detail = False
        page.on("pageerror", lambda err: errors.append(str(err)))
        page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)

        def serve(route):
            path = urlsplit(route.request.url).path
            if path.endswith("/drive") and route.request.method == "GET":
                drive_reads.append(path)
                mounted = case != "云盘重核" or len(drive_reads) == 1
                route.fulfill(json=dict(mounted=mounted, pending=False))
            elif path == f'/api/training/jobs/{KEYS["甲"]}/start' and route.request.method == "POST":
                starts.append(route.request.post_data_json)
                if case == "开始成功后切换":
                    pending.append(route)
                else:
                    route.fulfill(status=503, json={"detail": "合成启动暂时不可用"})
            elif delay_detail and path == f'/api/training/jobs/{KEYS["甲"]}' and route.request.method == "GET":
                pending.append(route)
            elif route.request.method == "GET":
                route.continue_()
            else:
                route.abort()
                errors.append("意外训练写请求")

        page.route(origin + "/api/training/**", serve)
        page.goto(origin + "/#/training")
        first = page.locator('input[maxlength="300"]').first
        second_check = page.locator('input[type="checkbox"][title]').nth(1)
        steps = page.get_by_label(re.compile("训练[步轮]数（越多"))
        server = page.get_by_role("checkbox", name=re.compile("服务器（登记"))
        drive = page.get_by_role("checkbox", name="该账号的谷歌云盘")
        dataset = page.get_by_role("checkbox", name=re.compile("同时保存切好的录音"))
        start = page.get_by_role("button", name="开始训练", exact=True)

        def select(label):
            title = label + "合成草稿"
            page.get_by_role("button", name=re.compile(title)).click()
            page.get_by_role("heading", name=title, exact=True).wait_for()
            first.wait_for()

        def edit(label):
            first.fill(label + "本地校对")
            second_check.uncheck()
            steps.select_option("500" if label == "甲" else "5")

        def assert_state(label, edited):
            expected = label + ("本地校对" if edited else "原句0")
            expected_steps = ("500" if edited else "1000") if label == "甲" else ("5" if edited else "3")
            self.assertEqual((first.input_value(), second_check.is_checked(), steps.input_value()),
                             (expected, not edited, expected_steps), "校对文字、片段勾选或训练参数归属不正确")

        def change(sql, params):
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as conn, conn:
                conn.execute(sql, params)

        def refresh(label):
            listing = origin + "/api/training/jobs"
            with page.expect_response(listing), page.expect_response(listing + "/" + KEYS[label]):
                page.get_by_title("刷新", exact=True).click()
            page.evaluate("() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))")

        select("甲")
        edit("甲")
        if case in ("独立草稿与失败重试", "云盘重核"):
            server.uncheck()
            drive.check()
            dataset.check()
            select("乙")
            assert_state("乙", False)
            self.assertTrue(server.is_checked() and not drive.is_checked(), "乙继承了甲的保存目标")
            edit("乙")
            select("甲")
            assert_state("甲", True)
            self.assertTrue(not server.is_checked() and drive.is_checked(), "甲选择的保存目标丢失")
            if case == "云盘重核":
                page.get_by_role("button", name="挂载谷歌云盘").wait_for()
                self.assertEqual(len(drive_reads), 2)
                self.assertFalse(start.is_enabled(), "切回甲时直接复用了过去的云盘挂载结果")
            else:
                dataset.wait_for()
                self.assertTrue(dataset.is_checked())
                for _ in range(2):
                    start.evaluate("button => button.scrollIntoView({block:'center', behavior:'instant'})")
                    with page.expect_response(lambda r: r.url.endswith("/start") and r.status == 503):
                        start.click()
                    failed = page.get_by_text("开始训练失败", exact=True).last
                    failed.wait_for()
                    page.get_by_role("button", name="关闭通知").last.click()
                    failed.wait_for(state="hidden")
                    select("乙")
                    assert_state("乙", True)
                    select("甲")
                    assert_state("甲", True)
                self.assertEqual(len(starts), 2)
                self.assertEqual(starts[0], starts[1])
                body = starts[0]
                self.assertEqual((body["steps"], body["save_server"], body["save_drive"], body["drive_dataset"]),
                                 (500, False, True, True))
                self.assertEqual(body["segments"][0]["text"], "甲本地校对")
                self.assertFalse(body["segments"][1]["enabled"])
        elif case == "同代刷新与离页":
            refresh("甲")
            assert_state("甲", True)
            page.goto(origin + "/#/accounts")
            first.wait_for(state="hidden")
            page.goto(origin + "/#/training")
            select("甲")
            assert_state("甲", False)
        elif case in ("原任务重新切句", "新录音同文"):
            if case == "原任务重新切句":
                fresh = segments("甲")
                fresh[2]["start"] += 0.5
                change("UPDATE training_jobs SET segments_json=? WHERE id=?", (json.dumps(fresh), KEYS["甲"]))
            else:
                change("UPDATE training_jobs SET source_seconds=90, updated_at=? WHERE id=?",
                       ("2026-01-01T00:02:00Z", KEYS["甲"]))
            refresh("甲")
            assert_state("甲", False)
        elif case == "等待新版详情":
            select("乙")
            fresh = segments("甲")
            fresh[0]["text"] = "这次重新识别的首句"
            change("UPDATE training_jobs SET segments_json=?, updated_at=? WHERE id=?",
                   (json.dumps(fresh), "2026-01-01T00:02:00Z", KEYS["甲"]))
            refresh("乙")
            delay_detail = True
            detail = origin + "/api/training/jobs/" + KEYS["甲"]
            with page.expect_request(detail):
                page.get_by_role("button", name=re.compile("甲合成草稿")).click()
            page.evaluate("() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))")
            try:
                self.assertFalse(first.is_visible() or (start.is_visible() and start.is_enabled()),
                                 "列表已报告新录音，但等待新详情时仍可把旧句子送去训练")
            finally:
                delay_detail = False
                with page.expect_response(detail):
                    pending[0].continue_()
            first.wait_for()
            self.assertEqual(first.input_value(), fresh[0]["text"])
            self.assertTrue(second_check.is_checked())
        elif case.startswith("后台"):
            select("乙")
            if case == "后台结束":
                change("UPDATE training_jobs SET status='cancelled' WHERE id=?", (KEYS["甲"],))
            else:
                change("DELETE FROM training_jobs WHERE id=?", (KEYS["甲"],))
            refresh("乙")
            reset_fixture(data)
            refresh("乙")
            select("甲")
            assert_state("甲", False)
        else:
            with page.expect_request(lambda r: r.url.endswith("/start")):
                start.click()
            select("乙")
            edit("乙")
            with page.expect_response(lambda r: r.url.endswith("/start")):
                pending[0].fulfill(json={})
            page.get_by_text("已开始训练", exact=True).wait_for()
            assert_state("乙", True)
            select("甲")
            assert_state("甲", False)
            self.assertEqual(len(starts), 1)
        if case not in ("独立草稿与失败重试", "开始成功后切换"):
            self.assertEqual(starts, [])
        self.assertFalse([err for err in errors if case != "独立草稿与失败重试" or "503" not in err])
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
