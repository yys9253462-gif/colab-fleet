"""通过真实演练归档接口核对聊天请求的模型与响应节点。"""

import json
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


class ChatArchiveTest(unittest.TestCase):
    def test_numeric_sampling_is_sent_and_reusable(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        errors = []
                        page.on("pageerror", lambda err: errors.append(str(err)))
                        page.goto(origin + "/#/playground?tab=chat&model=demo-model")
                        with page.expect_response(lambda r: r.url.endswith("/api/gateway/keys") and r.request.method == "POST"):
                            page.get_by_role("button", name="签发", exact=True).click()
                        if width < 1024:
                            page.get_by_role("button", name=re.compile("采样参数与人设")).click()
                        fields = [page.get_by_label(label) for label in ("温度", "核采样", "最大输出")]
                        for field, value in zip(fields, ("0", "0.65", "32")):
                            field.fill(value)
                        self.assertEqual(errors, [], "手填采样参数时不应有页面错误")
                        submitted = []

                        def respond(route):
                            submitted.append(route.request.post_data_json)
                            route.fulfill(json={"choices": [{"message": {"content": "收到"}}]})

                        page.route("**/v1/chat/completions", respond)
                        prompt = f"手填采样参数 {width}"
                        entry = page.get_by_placeholder(re.compile("输入测试消息"))
                        entry.fill(prompt)
                        with page.expect_response(lambda r: r.url.endswith("/api/gateway/playground/tasks") and r.request.method == "POST", timeout=4000):
                            entry.press("Enter")
                        expected = {"temperature": 0, "top_p": 0.65, "max_tokens": 32}
                        self.assertEqual({k: submitted[0][k] for k in expected}, expected)
                        saved = api.get(origin + "/api/gateway/playground/tasks", headers=headers).json()["items"]
                        self.assertEqual(next(t for t in saved if t["prompt"] == prompt)["params"], expected)
                        page.get_by_role("button", name="恢复中性默认", exact=True).click()
                        for field in fields:
                            expect(field).to_have_value("")
                        page.get_by_title("复用该条记录的模态、模型与提示词").first.click()
                        expect(entry).to_have_value(prompt)
                        for field, value in zip(fields, ("0", "0.65", "32")):
                            expect(field).to_have_value(value)
                        self.assertEqual(errors, [])
                    finally:
                        context.close()

    def test_archive_keeps_requested_model_and_returned_node(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            deployments = []
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                for ident, model in [("a1", "demo/chat-a"), ("a2", "demo/chat-a"), ("b", "demo/chat-b")]:
                    db.execute("""INSERT INTO pool_nodes(id,name,gpu_type,mode,created_at,updated_at,last_heartbeat_at)
                            VALUES(?,?,'T4','simulation',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""", (ident, ident))
                    deployments.append(dict(id="d-" + ident, node_id=ident, node_name=ident, model_name=model,
                                            status="running", tuning_protocol="openai-chat", recipe_name="演练文本"))
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("切换模型", "同模型副本", "无节点回执"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                page.route("**/api/recipes/deployments*", lambda route: route.fulfill(json={"items": deployments, "total": len(deployments)}))
                                page.goto(origin + "/#/playground?tab=chat&model=demo%2Fchat-a")
                                select = page.get_by_label("选择在线模型", exact=True)
                                expect(select).to_have_value("demo/chat-a")
                                with page.expect_response(lambda r: r.url.endswith("/api/gateway/keys") and r.request.method == "POST"):
                                    page.get_by_role("button", name="签发", exact=True).click()
                                held = []
                                page.route("**/v1/chat/completions", lambda route: held.append(route))
                                prompt = f"{width} {case} 对话"
                                field = page.get_by_placeholder(re.compile("输入测试消息"))
                                field.fill(prompt)
                                with page.expect_request(lambda r: r.url.endswith("/v1/chat/completions")):
                                    field.press("Enter")
                                self.assertEqual(held[0].request.post_data_json["model"], "demo/chat-a")
                                if case == "切换模型":
                                    select.select_option("demo/chat-b")
                                response_headers = {"content-type": "text/event-stream"}
                                if case != "无节点回执":
                                    response_headers["X-Nexus-Node-Id"] = "a2"
                                chunk = {"choices": [{"delta": {"content": "原请求的答复"}}]}
                                with page.expect_response(lambda r: r.url.endswith("/api/gateway/playground/tasks") and r.request.method == "POST") as posted:
                                    held[0].fulfill(headers=response_headers, body="data: " + json.dumps(chunk) + "\n\ndata: [DONE]\n\n")
                                self.assertTrue(posted.value.ok)
                                tasks = api.get(origin + "/api/gateway/playground/tasks", headers=headers).json()["items"]
                                saved = next(t for t in tasks if t["prompt"] == prompt)
                                self.assertEqual((saved["task_type"], saved["model"], saved.get("node_id") or ""),
                                                 ("chat", "demo/chat-a", "" if case == "无节点回执" else "a2"))
                                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                            finally:
                                page.close()
                finally:
                    context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
