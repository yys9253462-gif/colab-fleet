"""训练列表与任务详情失败时分别提示，已有进度和校对草稿保持可见。"""

import json
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import TimeoutError as PlaywrightTimeout, expect

from browser_simulation import isolated_training, login, simulation


PREPARING = "train-000000000011"
REVIEW = "train-000000000012"


def seed(data):
    segments = json.dumps([{"idx": 0, "start": 0, "end": 4, "text": "原始文字", "enabled": True}], ensure_ascii=False)
    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as conn, conn:
        conn.executemany("""INSERT INTO training_jobs(id,name,node_id,status,message,segments_json,created_at,updated_at)
                        VALUES(?,?,'synthetic',?,?,?,?,?)""", [
            (PREPARING, "甲整理中", "preparing", "正在准备录音", "[]", "2026-12-10T03:00:00Z", "2026-12-10T03:00:00Z"),
            (REVIEW, "乙校对稿", "review", "请校对", segments, "2026-12-10T02:00:00Z", "2026-12-10T02:00:00Z"),
        ])

def browser_errors(page):
    errors = []
    page.on("pageerror", lambda error: errors.append(str(error)))
    page.on("console", lambda message: errors.append(message.text) if message.type == "error"
            and not message.text.startswith("Failed to load resource: the server responded with a status of 503") else None)
    return errors


class TrainingReadErrors(unittest.TestCase):
    def test_successful_empty_list_is_shown_as_empty(self):
        with simulation(BINARY) as (origin, password, browser, _, _, _):
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        errors = browser_errors(page)
                        with page.expect_response(lambda r: r.url.endswith("/api/training/jobs") and r.status == 200):
                            page.goto(origin + "/#/training")
                        expect(page.get_by_text("还没有训练任务。", exact=True)).to_be_visible()
                        self.assertEqual(page.get_by_role("alert").filter(has_text="训练任务列表").count(), 0)
                        self.assertFalse(errors)
                    finally:
                        context.close()

    def test_preparing_detail_keeps_polling_after_initial_error(self):
        with isolated_training(BINARY) as (origin, password, browser, _, _, data):
            seed(data)
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        errors = browser_errors(page)
                        path = f"/api/training/jobs/{PREPARING}"
                        hits = []

                        def respond(route):
                            hits.append(1)
                            if len(hits) <= 2:  # 包括查询库默认的一次重试。
                                route.fulfill(status=503, json={"detail": "演练节点暂不可读"})
                            else:
                                route.continue_()

                        page.route("**" + path, respond)
                        with page.expect_response(lambda res: res.url.endswith(path) and res.status == 503):
                            page.goto(origin + "/#/training")
                        try:
                            page.get_by_text("正在准备录音", exact=True).wait_for(timeout=8500)
                        except PlaywrightTimeout:
                            self.fail(f"列表已显示整理中，首次详情失败后未自动恢复，详情请求 {len(hits)} 次")
                        self.assertGreaterEqual(len(hits), 3)
                        self.assertFalse(errors)
                    finally:
                        context.close()

    def test_first_read_and_refresh_can_retry(self):
        with isolated_training(BINARY) as (origin, password, browser, _, _, data):
            seed(data)
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for area in ("列表", "详情"):
                        for cached in (False, True):
                            with self.subTest(width=width, area=area, cached=cached):
                                page = context.new_page()
                                try:
                                    self.check_case(page, origin, area, cached)
                                finally:
                                    page.close()
                finally:
                    context.close()

    def check_case(self, page, origin, area, cached):
        errors = browser_errors(page)
        listing = area == "列表"
        path = "/api/training/jobs" if listing else f"/api/training/jobs/{REVIEW}"
        failing = not cached
        writes = []
        page.on("request", lambda req: writes.append(req.method) if "/api/training/" in req.url and req.method != "GET" else None)
        page.route("**" + path, lambda r: r.fulfill(status=503, json={"detail": "本地演练读取暂时失败"})
                   if failing else r.continue_())
        empty = page.get_by_text("还没有训练任务。", exact=True)
        detail = page.get_by_role("heading", name="乙校对稿", exact=True)
        field = page.locator('input[maxlength="300"]')
        refresh = page.locator("aside").get_by_title("刷新", exact=True)
        if listing and not cached:
            with page.expect_response(lambda res: res.url.endswith(path) and res.status == 503):
                page.goto(origin + "/#/training")
        else:
            page.goto(origin + "/#/training")
            choose = page.get_by_role("button", name=re.compile("乙校对稿"))
            if not cached:
                with page.expect_response(lambda res: res.url.endswith(path) and res.status == 503):
                    choose.click()
            else:
                choose.click()
                detail.wait_for()
                field.fill("尚未提交的校对文字")
                failing = True
                with page.expect_response(lambda res: res.url.endswith(path) and res.status == 503):
                    refresh.click()
        title = ("训练任务列表" if listing else "训练任务详情") + ("刷新失败" if cached else "读取失败")
        alert = page.get_by_role("alert").filter(has_text=title)
        try:
            alert.wait_for(timeout=1800)
        except PlaywrightTimeout:
            self.fail(f"{area}错误未显示，是否误报空库={empty.is_visible()}")
        self.assertFalse(empty.is_visible())
        if cached:
            expect(field).to_have_value("尚未提交的校对文字")
        failing = False
        with page.expect_response(lambda res: res.url.endswith(path) and res.status == 200):
            alert.get_by_role("button", name="立即重试").click()
        alert.wait_for(state="detached")
        if listing and not cached:
            page.get_by_role("button", name=re.compile("乙校对稿")).click()
        detail.wait_for()
        expect(field).to_have_value("尚未提交的校对文字" if cached else "原始文字")
        self.assertFalse(writes)
        self.assertFalse(errors)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
