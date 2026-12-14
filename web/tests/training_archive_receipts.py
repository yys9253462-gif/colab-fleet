"""在演练库核对训练结果的保存状态和删除提示，不访问云盘或真实显卡。"""
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import isolated_training, login


DRIVE_PATH = "我的云端硬盘/星穹训练/演练音色-20261212-1500"
DRIVE_ERROR = "云盘保存失败：演练空间不足"
EXPORT_ERROR = "导出训练结果失败：演练节点连接中断"
# 旧版 finishArchive 可设置 done，且把云盘报错附在「已完成」后面。
JOBS = [
    ("导出中断", "failed", 1, 0, "voice-000000000001", "", "", EXPORT_ERROR),
    ("云盘无回执", "done", 0, 1, "", "", "已完成", ""),
    ("云盘空白路径", "done", 0, 1, "", " \t ", f"已完成；已存到谷歌云盘： \t （{DRIVE_ERROR}）", ""),
    ("云盘缺路径有编号", "done", 0, 1, "voice-000000000004", "", f"已完成（{DRIVE_ERROR}）", ""),
    ("仅云盘保存", "done", 0, 1, "", DRIVE_PATH, f"已完成；已存到谷歌云盘：{DRIVE_PATH}", ""),
    ("双选服务器成功", "done", 1, 1, "voice-000000000006", "", f"已完成，可在 VoxCPM2 里选择音色（{DRIVE_ERROR}）", ""),
    ("仅服务器保存", "done", 1, 0, "voice-000000000007", "", "已完成，可在 VoxCPM2 里选择音色", ""),
    ("云盘写入失败", "failed", 0, 1, "", "", "", DRIVE_ERROR),
    ("双选云盘成功", "failed", 1, 1, "voice-000000000009", DRIVE_PATH, "", "下载训练结果到服务器失败：演练传输中断"),
]


def seed(data):
    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
        db.executemany(
            """INSERT INTO training_jobs(id,name,status,save_server,save_drive,voice_id,drive_path,
                                          message,error,node_id,created_at,updated_at)
               VALUES(?,?,?,?,?,?,?,?,?,'演练显卡',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""",
            [(f"train-{i:012d}", *row) for i, row in enumerate(JOBS, 1)],
        )


class TrainingArchiveReceipts(unittest.TestCase):
    def test_archive_status_and_delete_notice(self):
        with isolated_training(BINARY) as (origin, password, browser, _, _, data):
            seed(data)
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    page = context.new_page()
                    errors, writes = [], []
                    page.on("pageerror", lambda error: errors.append(str(error)))
                    page.on("request", lambda req: writes.append(req.method)
                            if "/api/training/" in req.url and req.method != "GET" else None)
                    page.goto(origin + "/#/training")
                    for row in JOBS:
                        with self.subTest(width=width, task=row[0]):
                            self.check_job(page, *row)
                    self.assertFalse(errors)
                    self.assertFalse(writes, "首次点击删除应只要求确认")
                finally:
                    context.close()

    def check_job(self, page, name, status, server, drive, voice, path, message, error):
        item = page.get_by_role("button", name=re.compile(name))
        item.click()
        heading = page.get_by_role("heading", name=name, exact=True)
        expect(heading).to_be_visible()
        detail = page.locator("section").filter(has=heading)
        body = detail.inner_text()
        listed = item.inner_text()
        if error:
            self.assertIn(error, body)
        if DRIVE_ERROR in message:
            self.assertIn(DRIVE_ERROR, body)
        if path.strip():
            self.assertIn("谷歌云盘位置：" + path, body)

        if status == "failed":
            self.assertIn("失败", listed)
            self.assertNotIn("已完成", body)
        elif drive and not server and not path.strip():
            self.assertNotIn("已完成", listed)
            self.assertNotIn("已完成", body)
            self.assertNotIn("已存到谷歌云盘", body)
            self.assertNotIn("谷歌云盘位置", body)
            self.assertIn("未确认", listed)
            self.assertIn("未确认", body)
            self.assertRegex(body, "核对.*云盘.*显卡.*删除")
        else:
            self.assertIn("已完成", listed)
            self.assertIn("已完成", body)
            self.assertNotIn("未确认", body)

        archived = status == "done" and server and bool(voice)
        delete = detail.get_by_role("button", name=re.compile("^删除任务"))
        self.assertEqual(delete.inner_text(), "删除任务（音色保留）" if archived else "删除任务")
        for action in ("下载训练结果", "去试验场使用"):
            self.assertEqual(detail.get_by_role("button", name=re.compile(action)).is_visible(), bool(archived))
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
        delete.click()
        expect(detail.get_by_role("button", name="再点一次删除", exact=True)).to_be_visible()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
