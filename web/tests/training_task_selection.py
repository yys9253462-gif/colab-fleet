"""验证训练任务的删除和停止确认只作用于当时选中的任务。"""

import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import isolated_training, login


def seed_jobs(data):
    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as conn, conn:
        conn.executemany(
            """INSERT INTO training_jobs (id, name, node_id, status, created_at, updated_at)
               VALUES (?, ?, 'selection-test-node', ?, ?, CURRENT_TIMESTAMP)""",
            [(f"train-{idx:012d}", name, status, f"2026-01-01 00:00:0{idx}")
             for idx, (name, status) in enumerate([
                 ("甲草稿", "review"), ("乙草稿", "review"),
                 ("甲训练", "training"), ("乙训练", "training"),
                 ("最新草稿", "review")], start=1)],
        )


def select_job(page, name):
    page.get_by_role("button", name=re.compile(name)).click()
    expect(page.get_by_role("heading", name=name, exact=True)).to_be_visible()


def check_confirmation(page, action):
    if action == "delete":
        name, first, confirm = "草稿", "删除任务", "再点一次删除"
        method, target = "DELETE", "/api/training/jobs/train-000000000002"
    else:
        name, first, confirm = "训练", "停止训练", "再点一次停止"
        method, target = "POST", "/api/training/jobs/train-000000000004/cancel"
    writes = []

    def capture(route):
        if route.request.method == method:
            writes.append(urlsplit(route.request.url).path)
            route.fulfill(status=200, json={})
        else:
            route.continue_()

    page.route("**/api/training/jobs/**", capture)
    select_job(page, "甲" + name)
    page.get_by_role("button", name=first, exact=True).click()
    expect(page.get_by_role("button", name=confirm, exact=True)).to_be_visible()
    select_job(page, "乙" + name)
    # 无论旧页面此时显示初始按钮还是确认按钮，都实际点一次并记录发出的请求。
    page.get_by_role("button", name=re.compile(f"^({first}|{confirm})$")).click()
    try:
        expect(page.get_by_role("button", name=confirm, exact=True)).to_be_visible(timeout=1500)
    finally:
        assert writes == [], f"切到乙任务后第一次点击就发出了 {writes}"
    with page.expect_response(lambda r: r.request.method == method and urlsplit(r.url).path == target):
        page.get_by_role("button", name=confirm, exact=True).click()
    assert writes == [target]


def check_late_delete(page):
    target = "/api/training/jobs/train-000000000001"
    held = []

    def hold_delete(route):
        if route.request.method == "DELETE":
            held.append(route)
        else:
            route.continue_()

    page.route("**" + target, hold_delete)
    select_job(page, "甲草稿")
    page.get_by_role("button", name="删除任务", exact=True).click()
    with page.expect_request(lambda r: r.method == "DELETE" and urlsplit(r.url).path == target):
        page.get_by_role("button", name="再点一次删除", exact=True).click()
    select_job(page, "乙草稿")
    # 放行真实删除，让列表刷新；当前选中的乙既不是删除对象，也不是列表首项。
    with page.expect_response(lambda r: r.request.method == "GET" and urlsplit(r.url).path == "/api/training/jobs"):
        held[0].continue_()
    expect(page.get_by_role("button", name=re.compile("甲草稿"))).to_have_count(0)
    expect(page.get_by_role("heading", name="乙草稿", exact=True)).to_be_visible(timeout=1500)


class TrainingTaskSelectionTest(unittest.TestCase):
    def run_case(self, check):
        for width in (1440, 390):
            with self.subTest(width=width), isolated_training(BINARY) as (origin, password, browser, _, _, data):
                seed_jobs(data)
                context = login(browser, width, origin, password)
                try:
                    page = context.new_page()
                    errors = []
                    page.on("pageerror", lambda err: errors.append(str(err)))
                    page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
                    page.goto(origin + "/#/training")
                    check(page)
                    self.assertFalse(errors, errors)
                    self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                finally:
                    context.close()

    def test_delete_confirmation_is_per_job(self):
        self.run_case(lambda page: check_confirmation(page, "delete"))

    def test_stop_confirmation_is_per_job(self):
        self.run_case(lambda page: check_confirmation(page, "cancel"))

    def test_late_delete_keeps_current_selection(self):
        self.run_case(check_late_delete)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
