"""在本机演练库核对试验场归档故障和收藏。"""
import re
import sys
import unittest
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


class PlaygroundHistoryFailureTest(unittest.TestCase):
    def test_archive_failures_are_visible_and_retryable(self):
        for case in ("收藏删除失败", "首次读取失败", "刷新失败", "生成成功归档失败"):
            for width in (1440, 390):
                with self.subTest(case=case, width=width), simulation(BINARY) as fixtures:
                    origin, password, browser, api, headers, directory = fixtures
                    context = login(browser, width, origin, password)
                    try:
                        self.check(context.new_page(), origin, api, headers, case)
                    finally:
                        context.close()
                self.assertFalse(Path(directory).exists())

    def check(self, page, origin, api, headers, case):
        endpoint = origin + "/api/gateway/playground/tasks"
        prompt = "用于核对归档的本机记录"
        created = api.post(endpoint, headers=headers,
                           data={"model": "demo-model", "prompt": prompt, "task_type": "chat"})
        self.assertTrue(created.ok)
        task = created.json()["id"]
        history = page.locator("section").filter(has=page.get_by_role("heading", name=re.compile("试验场归档")))
        toasts = page.get_by_test_id("nexus-toast-stack")
        errors = []
        page.on("pageerror", lambda exc: errors.append(str(exc)))
        fail_read = case == "首次读取失败"
        delete_calls = []
        writes = []

        def respond(route):
            method = route.request.method
            if method == "GET" and fail_read:
                route.fulfill(status=503, json={"detail": "演练历史暂时不可读取"})
            elif method == "DELETE":
                delete_calls.append(route.request.url)
                if len(delete_calls) == 1:
                    route.fulfill(status=503, json={"detail": "演练暂时无法删除"})
                else:
                    route.continue_()
            elif method == "POST" and case == "生成成功归档失败":
                writes.append(route.request.post_data_json)
                route.fulfill(status=503, json={"detail": "演练暂时无法保存"})
            else:
                route.continue_()

        page.route(endpoint + "**", respond)
        page.goto(origin + "/#/playground?tab=chat&model=demo-model")
        if case == "收藏删除失败":
            star = history.get_by_title("星标收藏置顶")
            star.click()
            history.get_by_role("button", name="收藏", exact=True).click()
            history.get_by_title("删除记录", exact=True).click()
            with page.expect_response(lambda r: r.request.method == "DELETE" and r.status == 503):
                page.get_by_role("button", name="确认删除", exact=True).click()
            expect(history.get_by_title("取消收藏", exact=True)).to_have_count(1, timeout=2500)
            expect(toasts).to_contain_text("演练暂时无法删除")
            page.reload()
            expect(history.get_by_title("取消收藏")).to_be_visible()
            history.get_by_title("删除记录", exact=True).click()
            with page.expect_response(lambda r: r.request.method == "DELETE" and r.ok):
                page.get_by_role("button", name="确认删除", exact=True).click()
            expect(history).to_contain_text("暂无试验场归档记录")
            self.assertEqual(delete_calls, [endpoint + "/" + task] * 2)
            self.assertEqual(api.get(endpoint, headers=headers).json()["total"], 0)
            self.assertNotIn(task, page.evaluate("localStorage.getItem('nexus_v2_playground_starred_tasks')") or "")
        elif case in ("首次读取失败", "刷新失败"):
            if case == "刷新失败":
                expect(history).to_contain_text(prompt)
                fail_read = True
                page.get_by_title("刷新在线模型与归档").click()
            expect(history.get_by_role("alert")).to_contain_text("演练历史暂时不可读取", timeout=10000)
            expect(history).not_to_contain_text("暂无试验场归档记录")
            if case == "刷新失败":
                expect(history).to_contain_text(prompt)
            fail_read = False
            history.get_by_role("button", name="立即重试").click()
            expect(history.get_by_role("alert")).to_have_count(0)
            expect(history).to_contain_text(prompt)
        else:
            with page.expect_response(lambda r: r.url.endswith("/api/gateway/keys") and r.ok and r.request.method == "POST"):
                page.get_by_role("button", name="签发", exact=True).click()
            page.route("**/v1/chat/completions", lambda r: r.fulfill(json={"choices": [{"message": {"content": "本机生成的回复"}}]}))
            entry = page.get_by_placeholder(re.compile("输入测试消息"))
            entry.fill("本机生成测试")
            with page.expect_response(lambda r: r.request.method == "POST" and r.url == endpoint and r.status == 503):
                entry.press("Enter")
            expect(page.get_by_text("本机生成的回复", exact=True)).to_be_visible()
            expect(toasts).to_contain_text("归档", timeout=2500)
            expect(toasts).to_contain_text("演练暂时无法保存")
            self.assertEqual(len(writes), 1)
            self.assertEqual(api.get(endpoint, headers=headers).json()["total"], 1)
        self.assertEqual(errors, [])
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
