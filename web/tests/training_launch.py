"""在本地演练服务中验证等待显卡回执期间的按钮、表单与接口提示。"""

import json
import re
import sqlite3
import sys
import unittest
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import isolated_training, login, simulation


DRAFT = "train-000000000001"
PENDING = "train-000000000002"


def seed_jobs(data):
    # 模拟卡没有语音切句和 GPU。准备两条同卡记录，取消请求仍交给演练后端。
    segments = [dict(idx=i, start=i * 3, end=(i + 1) * 3, enabled=True, text=f"第{i}段文字") for i in range(10)]
    conn = sqlite3.connect(Path(data, "nexus_v2.db"))
    try:
        with conn:
            conn.executemany(
                """INSERT INTO training_jobs (id, name, node_id, status, message, segments_json,
                       source_seconds, created_at, updated_at)
                   VALUES (?, ?, 'nexus-test-node', ?, ?, ?, 65, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)""",
                [(DRAFT, "第二份录音", "review", "", json.dumps(segments)),
                 (PENDING, "正在启动的录音", "training", "正在启动训练", json.dumps(segments))],
            )
    finally:
        conn.close()


def check_launch(page, origin):
    errors, conflicts = [], []
    page.on("pageerror", lambda exc: errors.append(str(exc)))
    page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
    page.on("response", lambda res: conflicts.append(urlsplit(res.url).path) if res.status == 409 else None)
    page.goto(origin + "/#/training")
    page.get_by_role("button", name=re.compile("第二份录音")).click()
    start = page.get_by_role("button", name="开始训练", exact=True)
    expect(start).to_be_enabled()
    checkbox = page.get_by_title("取消勾选则不参与训练").first
    checkbox.uncheck()
    expect(start).to_be_disabled()
    page.get_by_title("勾选参与训练", exact=True).check()
    save = page.get_by_role("checkbox", name=re.compile("服务器"))
    save.uncheck()
    expect(start).to_be_disabled()
    save.check()

    # 临时库没有实际显卡，模拟同卡冲突的启动响应，核对浏览器提交的实际参数。
    start_url = origin + f"/api/training/jobs/{DRAFT}/start"
    page.route(start_url, lambda r: r.fulfill(status=409, json={"detail": "这张卡上已有训练任务在进行，请等它结束"}))
    with page.expect_response(start_url) as start_response:
        start.click()
    assert start_response.value.status == 409
    assert start_response.value.request.method == "POST"
    assert start_response.value.request.post_data_json == {
        "segments": [dict(idx=i, enabled=True, text=f"第{i}段文字") for i in range(10)],
        "steps": 1000, "save_server": True, "save_drive": False, "drive_dataset": False
    }
    toast = page.get_by_test_id("nexus-toast-stack")
    expect(toast).to_contain_text("开始训练失败")
    expect(toast).to_contain_text("这张卡上已有训练任务在进行")

    page.goto(origin + "/#/accounts")
    page.goto(origin + "/#/training")
    page.get_by_role("button", name=re.compile("正在启动的录音")).click()
    expect(page.get_by_text("正在启动训练", exact=True)).to_be_visible()
    page.get_by_role("button", name="停止训练", exact=True).click()
    with page.expect_response(lambda r: r.url.endswith(f"/{PENDING}/cancel")) as cancel_response:
        page.get_by_role("button", name="再点一次停止", exact=True).click()
    assert cancel_response.value.status == 409
    expect(toast).to_contain_text("停止失败")
    expect(toast).to_contain_text("正在确认训练是否启动")
    page.reload()
    page.get_by_role("button", name=re.compile("正在启动的录音")).click()
    expect(page.get_by_text("正在启动训练", exact=True)).to_be_visible()
    assert page.evaluate("document.documentElement.scrollWidth <= innerWidth")
    assert conflicts == [f"/api/training/jobs/{DRAFT}/start", f"/api/training/jobs/{PENDING}/cancel"]
    assert all(msg.startswith("Failed to load resource: the server responded with a status of 409") for msg in errors), errors
    assert len(errors) <= len(conflicts)


class TrainingLaunchTest(unittest.TestCase):
    def test_simulation_rejects_training_before_reservation(self):
        with simulation(BINARY) as (_, _, _, api, headers, data):
            seed_jobs(data)
            path = f"/api/training/jobs/{DRAFT}"
            response = api.post(path + "/start", headers=headers, data={"save_server": True})
            # 真实历史任务在演练中不可枚举，也不能通过编号启动、下载或删除。
            self.assertEqual(response.status, 404)
            self.assertEqual(api.get("/api/training/jobs", headers=headers).json()["items"], [])
            self.assertEqual(api.get(path, headers=headers).status, 404)
            self.assertEqual(api.get(path + "/lora", headers=headers).status, 404)
            self.assertEqual(api.delete(path, headers=headers).status, 404)
            db = sqlite3.connect(Path(data, "nexus_v2.db"))
            try:
                self.assertEqual(db.execute("SELECT status,owner_id,owner_token FROM training_jobs WHERE id=?",
                                            (DRAFT,)).fetchone(), ("review", "", ""))
            finally:
                db.close()

    def test_pending_node_conflicts(self):
        with isolated_training(BINARY) as (origin, password, browser, _, _, data):
            seed_jobs(data)
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        check_launch(context.new_page(), origin)
                    finally:
                        context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
