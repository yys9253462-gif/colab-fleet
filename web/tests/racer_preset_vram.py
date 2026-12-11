"""在临时演练面板验证预设的最低显存在套用、另存和启动时保持一致。"""

import re
import sys
import time
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


class RacerPresetVRAMTest(unittest.TestCase):
    def test_logs_show_the_submitted_threshold(self):
        with simulation(BINARY) as (_, _, _, api, headers, _):
            account = api.post("/api/accounts", headers=headers, data={
                "alias": "日志演练", "email": "vram-log@example.invalid", "cu_balance": 30})
            self.assertTrue(account.ok)
            result = api.post("/api/racer/start", headers=headers, data={
                "account_ids": [account.json()["id"]], "gpu_priority": ["T4-16GB"],
                "min_vram_gb": 40.55, "max_attempts": 1, "execute_sync": True})
            self.assertTrue(result.ok)
            task = result.json()
            self.assertEqual(task["status"], "failed")
            messages = [entry["message"] for entry in task["logs"]]
            for label in ("最低显存", "低于下限"):
                with self.subTest(label=label):
                    self.assertTrue(any(label in msg and "40.55" in msg for msg in messages),
                                    f"{label}应保留设定值 40.55")

    def test_simulated_small_card_respects_preset(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, api, headers, _):
                self.assertTrue(api.post("/api/accounts", headers=headers, data={
                    "alias": "显存门槛", "email": "threshold@example.invalid", "cu_balance": 30}).ok)
                self.assertEqual(api.post("/api/racer/presets", headers=headers, data={
                    "name": "小卡验收", "gpu_tiers": ["T4-16GB"], "min_vram_gb": 40.5,
                    "poll_interval_seconds": 1, "max_rounds": 1}).status, 201)
                context = login(browser, width, origin, password)
                try:
                    page = context.new_page()
                    page.goto(origin + "/#/racer")
                    page.get_by_role("button", name="小卡验收", exact=True).click()
                    with page.expect_response(lambda r: r.request.method == "POST" and r.url.endswith("/api/racer/start")) as started:
                        page.get_by_role("button", name="启动并发抢卡", exact=True).click()
                    self.assertTrue(started.value.ok)
                    task_id = started.value.json()["id"]
                    end = time.monotonic() + 8
                    while time.monotonic() < end:
                        tasks = api.get("/api/racer/tasks", headers=headers).json()["items"]
                        task = next(t for t in tasks if t["id"] == task_id)
                        if task["status"] in ("succeeded", "failed", "cancelled"):
                            break
                        time.sleep(0.1)
                    self.assertEqual((task["status"], task["min_vram_gb"], task.get("winner_node_id")),
                                     ("failed", 40.5, None))
                    nodes = api.get("/api/pool/nodes", headers=headers).json()["items"] or []
                    self.assertEqual(nodes, [])
                finally:
                    context.close()

    def test_preset_threshold_is_saved_and_sent(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            response = api.post("/api/accounts", headers=headers, data={
                "alias": "演练账号", "email": "vram@example.invalid", "cu_balance": 50})
            self.assertTrue(response.ok)
            tiers = ["G4-Blackwell-96GB", "T4-16GB"]
            response = api.post("/api/racer/presets", headers=headers, data={
                "name": "至少四十", "gpu_tiers": tiers, "min_vram_gb": 40.5, "max_rounds": 2})
            self.assertEqual(response.status, 201)
            response = api.post("/api/racer/presets", headers=headers, data={"name": "不限显存", "gpu_tiers": tiers})
            self.assertEqual(response.status, 201)
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        errors = []
                        page.on("pageerror", lambda exc: errors.append(str(exc)))
                        page.goto(origin + "/#/racer")
                        page.get_by_role("button", name="至少四十", exact=True).click()
                        page.get_by_role("button", name="保存当前方案", exact=True).click()
                        modal = page.get_by_role("dialog")
                        copied = f"另存副本 {width}"
                        modal.get_by_placeholder(re.compile("旗舰保底方案")).fill(copied)
                        with page.expect_response(lambda r: r.request.method == "POST" and r.url.endswith("/api/racer/presets")) as saved:
                            modal.get_by_role("button", name="保存预设", exact=True).click()
                        self.assertEqual(saved.value.status, 201)
                        items = api.get("/api/racer/presets", headers=headers).json()["items"]
                        found = next(item for item in items if item["name"] == copied)
                        # 捕获实际表单提交，省去与参数传递无关的显卡分配。
                        page.route("**/api/racer/start", lambda r: r.fulfill(status=503, json={"detail": "测试到此结束"}))
                        start = page.get_by_role("button", name="启动并发抢卡", exact=True)
                        with page.expect_request(lambda r: r.method == "POST" and r.url.endswith("/api/racer/start")) as sent:
                            start.click()
                        body = sent.value.post_data_json
                        self.assertEqual((found["gpu_tiers"], body["gpu_priority"]), (tiers, tiers))
                        self.assertEqual((found["min_vram_gb"], body["min_vram_gb"]), (40.5, 40.5))
                        minimum = page.get_by_label("最低显存", exact=True)
                        expect(minimum).to_have_value("40.5")
                        for bad_value in ("-1", "129"):
                            minimum.fill(bad_value)
                            expect(start).to_be_disabled()
                            expect(page.get_by_role("button", name="保存当前方案", exact=True)).to_be_disabled()
                        minimum.fill("")
                        expect(start).to_be_enabled()
                        with page.expect_request(lambda r: r.method == "POST" and r.url.endswith("/api/racer/start")) as restored:
                            start.click()
                        self.assertEqual(restored.value.post_data_json["min_vram_gb"], 0)
                        page.get_by_role("button", name="至少四十", exact=True).click()
                        page.get_by_role("button", name="不限显存", exact=True).click()
                        expect(minimum).to_have_value("0")
                        expect(start).to_be_enabled()
                        self.assertEqual(errors, [])
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                    finally:
                        context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
