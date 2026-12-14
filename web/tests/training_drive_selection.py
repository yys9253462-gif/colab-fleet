"""在演练训练页核对切换任务时的云盘回执和训练数据保存选择。"""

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
               VALUES (?, ?, ?, 'review', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)""",
            [("train-000000000011", "甲云盘草稿", "node-a"),
             ("train-000000000012", "乙云盘草稿", "node-b")],
        )


def select_job(page, name):
    page.get_by_role("button", name=re.compile(name)).click()
    expect(page.get_by_role("heading", name=name, exact=True)).to_be_visible()


def check_late_receipt(page, stage):
    pending = []
    mounted = {"mounted": True, "pending": False}
    unmounted = {"mounted": False, "pending": False}
    needs_auth = {"mounted": False, "pending": True, "auth_url": "https://example.invalid/consent"}
    old_path = "/api/training/nodes/node-a/drive" + ("" if stage == "status" else "/" + stage)

    def respond(route):
        path = urlsplit(route.request.url).path
        if path == old_path:
            pending.append(route)
        elif path == "/api/training/nodes/node-a/drive" and stage == "finish":
            route.fulfill(json=needs_auth)
        else:
            route.fulfill(json=unmounted)

    page.route("**/api/training/nodes/**/drive**", respond)
    page.evaluate("""() => {
        window.testDriveOpened = false;
        window.open = () => { window.testDriveOpened = true; return null };
    }""")
    select_job(page, "甲云盘草稿")
    drive = page.get_by_role("checkbox", name="该账号的谷歌云盘")
    with page.expect_request(lambda req: urlsplit(req.url).path == old_path):
        drive.check()
        if stage == "begin":
            page.get_by_role("button", name="挂载谷歌云盘").click()
        elif stage == "finish":
            page.get_by_role("button", name="我已授权").click()
    select_job(page, "乙云盘草稿")
    with page.expect_response(lambda res: res.url.endswith("/node-b/drive")):
        drive.check()
    mount = page.get_by_role("button", name="挂载谷歌云盘")
    expect(mount).to_be_visible()
    with page.expect_response(lambda res: urlsplit(res.url).path == old_path):
        pending[0].fulfill(json=needs_auth if stage == "begin" else mounted)
    page.evaluate("new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))")
    expect(mount).to_be_visible(timeout=1000)
    assert not page.evaluate("Boolean(window.testDriveOpened)"), "切换后仍打开了上个账号的授权窗口"


def check_dataset_scope(page):
    page.route("**/api/training/nodes/**/drive", lambda route: route.fulfill(json={"mounted": True, "pending": False}))
    drive = page.get_by_role("checkbox", name="该账号的谷歌云盘")
    dataset = page.get_by_role("checkbox", name=re.compile("同时保存切好的录音和文字"))
    select_job(page, "甲云盘草稿")
    drive.check()
    dataset.check()
    select_job(page, "乙云盘草稿")
    drive.check()
    expect(dataset).to_be_visible()
    expect(dataset).not_to_be_checked(timeout=1000)


def check_selected_account_can_mount(page):
    replies = {
        "drive": {"mounted": False, "pending": False},
        "begin": {"mounted": False, "pending": True, "auth_url": "https://example.invalid/consent"},
        "finish": {"mounted": True, "pending": False},
    }
    page.route("**/api/training/nodes/node-a/drive**", lambda route: route.fulfill(
        json=replies[urlsplit(route.request.url).path.rsplit("/", 1)[-1]]))
    page.evaluate("""() => { window.open = url => { window.testConsentURL = url; return null }; }""")
    select_job(page, "甲云盘草稿")
    page.get_by_role("checkbox", name="该账号的谷歌云盘").check()
    page.get_by_role("button", name="挂载谷歌云盘").click()
    confirm = page.get_by_role("button", name="我已授权")
    expect(confirm).to_be_visible()
    assert page.evaluate("window.testConsentURL") == replies["begin"]["auth_url"]
    confirm.click()
    expect(page.get_by_text("云盘已挂载，会保存到", exact=False)).to_be_visible()


class TrainingDriveSelectionTest(unittest.TestCase):
    def test_drive_check_shows_reason_and_retries_same_node(self):
        with isolated_training(BINARY) as (origin, password, browser, _, _, data):
            seed_jobs(data)
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        reason = "连接显卡失败：运行时暂时不可达"
                        states = iter([{"mounted": False, "pending": False, "message": reason},
                                       {"mounted": True, "pending": False, "message": "谷歌云盘已挂载"}])
                        path = "/api/training/nodes/node-a/drive"
                        page.route("**" + path, lambda route: route.fulfill(json=next(states)))
                        page.goto(origin + "/#/training")
                        select_job(page, "甲云盘草稿")
                        with page.expect_response(lambda res: res.url.endswith(path)):
                            page.get_by_role("checkbox", name="该账号的谷歌云盘").check()
                        page.get_by_role("button", name="挂载谷歌云盘").wait_for()
                        self.assertTrue(page.get_by_text(reason, exact=True).is_visible(), "探测失败原因未在训练页显示")
                        with page.expect_response(lambda res: res.url.endswith(path)):
                            page.get_by_role("button", name="重新查询云盘状态").click()
                        expect(page.get_by_text("云盘已挂载，会保存到", exact=False)).to_be_visible()
                        self.assertFalse(page.get_by_text(reason, exact=True).is_visible())
                    finally:
                        context.close()

    def test_drive_replies_and_dataset_choice_belong_to_selected_job(self):
        with isolated_training(BINARY) as (origin, password, browser, _, _, data):
            seed_jobs(data)
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("status", "begin", "finish", "dataset", "current"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                page.goto(origin + "/#/training")
                                if case == "dataset":
                                    check_dataset_scope(page)
                                elif case == "current":
                                    check_selected_account_can_mount(page)
                                else:
                                    check_late_receipt(page, case)
                            finally:
                                page.close()
                finally:
                    context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
