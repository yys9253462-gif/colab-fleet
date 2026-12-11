"""检查聊天流提前结束后是否保留已收正文，并且只归档完整回答。"""

import json
import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


class ChatCompletionTest(unittest.TestCase):
    def test_incomplete_stream_is_not_archived_as_success(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        errors, posted = [], []
                        page.on("pageerror", lambda err: errors.append(str(err)))
                        page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
                        page.on("request", lambda req: posted.append(req.post_data_json["prompt"])
                                if req.method == "POST" and req.url.endswith("/api/gateway/playground/tasks") else None)
                        page.goto(origin + "/#/playground?tab=chat&model=demo-model")
                        with page.expect_response(lambda r: r.url.endswith("/api/gateway/keys") and r.request.method == "POST"):
                            page.get_by_role("button", name="签发", exact=True).click()
                        partial = f"只收到开头{width}"
                        complete = f"这次完整{width}"
                        prompt = f"流中断演练{width}"
                        requests = []

                        def respond(route):
                            requests.append(route.request.post_data_json["messages"][-1]["content"])
                            first = len(requests) == 1
                            chunk = {"choices": [{"delta": {"content": partial if first else complete}}]}
                            body = "data: " + json.dumps(chunk, ensure_ascii=False) + "\n\n"
                            if not first:
                                body += "data: [DONE]"  # 最后一个事件允许没有换行。
                            route.fulfill(content_type="text/event-stream; charset=utf-8", body=body)

                        page.route("**/v1/chat/completions", respond)
                        entry = page.get_by_placeholder(re.compile("输入测试消息"))
                        entry.fill(prompt)
                        entry.press("Enter")
                        expect(page.get_by_text(partial, exact=True).first).to_be_visible()
                        page.get_by_role("button", name="发送", exact=True).wait_for()
                        page.evaluate("new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))")
                        warning = page.get_by_text(re.compile("流式回复中断|流式回复提前结束|未收到结束标记")).first
                        self.assertEqual((warning.is_visible(), prompt in posted), (True, False),
                                         "断流应显示提示，并保留部分正文，不得成功归档")

                        with page.expect_response(lambda r: r.url.endswith("/api/gateway/playground/tasks")
                                                  and r.request.method == "POST") as saved:
                            page.get_by_title("重新生成本轮回复").click()
                        self.assertTrue(saved.value.ok)
                        self.assertEqual(requests, [prompt, prompt])
                        self.assertEqual(posted, [prompt])
                        items = api.get(origin + "/api/gateway/playground/tasks", headers=headers).json()["items"]
                        records = [(i["status"], i["output_text"]) for i in items if i["prompt"] == prompt]
                        self.assertEqual(records, [("succeeded", complete)])
                        self.assertFalse(errors)
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                    finally:
                        context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
