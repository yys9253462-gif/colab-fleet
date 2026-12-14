"""使用本机合成的归档字节，核对下载期间任务切换和重试。"""
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import expect
from browser_simulation import isolated_training, login


def archived_jobs(directory):
    files = {}
    with closing(sqlite3.connect(Path(directory) / "nexus_v2.db")) as db, db:
        for letter, name, model, weight in (("a", "甲测试音色", "voxcpm2", "lora_weights.safetensors"),
                                           ("b", "乙测试音色", "omnivoice", "adapter_model.safetensors")):
            job, voice = "train-" + letter * 12, "voice-" + letter * 12
            body = (name + "：这只是下载测试").encode() + bytes([0, 255, ord(letter)])
            path = Path(directory) / "voice_loras" / voice / weight
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(body)
            db.execute("""INSERT INTO training_jobs(id,name,node_id,model,status,voice_id,lora_bytes,created_at,updated_at)
                          VALUES(?,?,'演练节点',?,'done',?,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""",
                       (job, name, model, voice, len(body)))
            files[letter] = (job, name, model, body, path)
    return files


class TrainingWeightDownloadTest(unittest.TestCase):
    def test_incomplete_response_is_not_saved(self):
        for width in (1440, 390):
            with self.subTest(width=width), isolated_training(BINARY) as (origin, password, browser, _, _, data):
                j, name, _, body, _ = archived_jobs(data)["a"]
                ctx = login(browser, width, origin, password)
                try:
                    page = ctx.new_page()
                    downloads = []
                    page.on("download", lambda download: downloads.append(download))
                    page.route("**/api/training/jobs/" + j + "/lora",
                               lambda route: route.fulfill(content_type="application/octet-stream", body=body[:-2]))
                    page.goto(origin + "/#/training")
                    page.get_by_role("button", name=re.compile(name)).click()
                    page.get_by_role("button", name=re.compile("下载训练结果")).click()
                    expect(page.get_by_test_id("nexus-toast-stack")).to_contain_text("大小与归档记录不符", timeout=2000)
                    self.assertEqual(len(downloads), 0)
                finally:
                    ctx.close()

    def test_saved_results_stay_bound_to_job(self):
        for width in (1440, 390):
            for case in ("切换后下载", "新详情未到", "重复点击", "文件缺失重试"):
                with self.subTest(width=width, case=case), isolated_training(BINARY) as (origin, password, browser, _, _, data):
                    jobs = archived_jobs(data)
                    ctx = login(browser, width, origin, password)
                    try:
                        self.check(ctx.new_page(), origin, jobs, case)
                    finally:
                        ctx.close()
                self.assertFalse(Path(data).exists())

    def check(self, page, origin, jobs, case):
        j, name, model, body, path = jobs["a"]
        peer, peer_name, peer_model, peer_body, _ = jobs["b"]
        endpoint = origin + "/api/training/jobs/" + j + "/lora"
        errors, requests, pending_details = [], [], []
        page.on("pageerror", lambda exc: errors.append(str(exc)))
        page.on("request", lambda req: requests.append(req.method) if req.url == endpoint else None)
        page.goto(origin + "/#/training")
        page.get_by_role("button", name=re.compile(name)).click()
        expect(page.get_by_role("heading", name=name, exact=True)).to_be_visible()
        button = page.get_by_role("button", name=re.compile("下载训练结果|正在下载"))
        if case == "文件缺失重试":
            path.unlink()
            with page.expect_response(lambda r: r.url == endpoint) as missing:
                button.click()
            self.assertEqual(missing.value.status, 404)
            expect(page.get_by_test_id("nexus-toast-stack")).to_contain_text("训练结果不存在", timeout=2000)
            path.write_bytes(body)
            with page.expect_download() as saving:
                button.click()
        else:
            held = []
            page.route(endpoint, lambda route: held.append(route))
            with page.expect_request(lambda r: r.url == endpoint):
                button.click()
            if case == "重复点击":
                if button.is_enabled():
                    button.click()
                self.assertEqual(requests, ["GET"], "同一任务的下载尚未结束时应去重")
            else:
                if case == "新详情未到":
                    # 让乙的详情停留在加载阶段，而甲的真实文件已经能返回。
                    page.route(origin + "/api/training/jobs/" + peer, lambda route: pending_details.append(route))
                page.get_by_role("button", name=re.compile(peer_name)).click()
                if case == "新详情未到":
                    expect(page.get_by_role("heading", name=name, exact=True)).to_have_count(0)
                else:
                    expect(page.get_by_role("heading", name=peer_name, exact=True)).to_be_visible()
                    expect(button).to_be_enabled()
                    with page.expect_download() as second:
                        button.click()
                    other = second.value
                    try:
                        self.assertEqual(other.suggested_filename, f"{peer_name}-{peer_model}-adapter_model.safetensors")
                        self.assertEqual(Path(other.path()).read_bytes(), peer_body)
                    finally:
                        other.delete()
            with page.expect_download(timeout=3000) as saving:
                held[0].continue_()
        download = saving.value
        try:
            self.assertEqual(download.suggested_filename, f"{name}-{model}-lora_weights.safetensors")
            self.assertEqual(Path(download.path()).read_bytes(), body)
        finally:
            download.delete()
        for held_detail in pending_details:
            held_detail.continue_()
        self.assertFalse(errors)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
