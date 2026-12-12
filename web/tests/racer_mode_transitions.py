"""旧标签的抢卡操作必须绑定当时所见模式；全部操作由回环浏览器夹具接收。"""
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation
from racer_experience import add_account, history_item


MODE_CHANGE = "运行模式已切换，请确认当前模式后再申请。"
LABELS = {"simulation": "演练样本", "live": "真实模式样本"}


class RacerModeTransitionTest(unittest.TestCase):
    def test_submissions_are_bound_to_displayed_mode(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            self.assertEqual(urlsplit(origin).hostname, "127.0.0.1")
            self.assertEqual(api.get("/api/health").json()["mode"], "simulation")
            paid = add_account(api, headers, "r57-paid", 100)
            zero = add_account(api, headers, "r57-zero", 0)
            summary = api.get("/api/accounts", headers=headers).json()
            settings = api.get("/api/settings", headers=headers).json()
            for width in (1440, 390):
                for form in ("单卡", "竞速", "零余额", "历史重跑"):
                    for switch in ((False, True, None) if form in ("单卡", "竞速") else (False, True)):
                        with self.subTest(width=width, form=form, switch=switch):
                            context = login(browser, width, origin, password)
                            try:
                                self.check(context.new_page(), origin, summary, settings, paid, zero, form, switch, width)
                            finally:
                                context.close()
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db:
                self.assertEqual(db.execute("SELECT COUNT(*) FROM racer_tasks").fetchone()[0], 0)
                self.assertEqual(db.execute("SELECT COUNT(*) FROM pool_nodes").fetchone()[0], 0)
        self.assertFalse(Path(data).exists())

    def check(self, page, origin, summary, settings, paid, zero, form, switch, width):
        # 只改变下面的回环视图。底层独立服务在整个测试中始终处于 simulation。
        initial = "simulation" if switch or width == 1440 else "live"
        mode = initial
        histories = {m: dict(history_item("r57-" + m, label + "历史", "failed", "合成结束记录", "error"),
                             mode=m, account_ids=[paid]) for m, label in LABELS.items()}
        account_reads, task_reads, calls, rejected = [], [], [], []
        errors = []
        page.set_default_timeout(4500)
        page.on("pageerror", lambda _: errors.append("页面脚本出错"))

        def unexpected(route):
            rejected.append(True)
            route.abort()

        def accounts(route):
            account_reads.append(mode)
            items = [dict(item, cli_managed=True, cli_web_oauth=False, cu_balance_reported=True,
                          cu_balance=0 if item["id"] == zero else 100, active_gpu_count=0,
                          alias=LABELS[mode] + ("零" if item["id"] == zero else "通常"))
                     for item in summary["items"]]
            route.fulfill(json=dict(summary, mode=None if switch is None else mode, items=items))

        def racer(route):
            path = urlsplit(route.request.url).path
            if route.request.method == "GET":
                if path == "/api/racer/tasks":
                    task_reads.append(mode)
                    route.fulfill(json={"items": [histories[mode]], "total": 1})
                else:
                    route.continue_()
                return
            if route.request.method != "POST" or (path != "/api/racer/start" and not path.endswith("/retry")):
                unexpected(route)
                return
            body = route.request.post_data_json if route.request.post_data else {}
            calls.append((path, body))
            if path == "/api/racer/start":
                expected = body.get("expected_mode")
            else:
                source = next((t for t in histories.values() if path == f'/api/racer/tasks/{t["id"]}/retry'), None)
                self.assertIsNotNone(source)
                # 服务端代理按原历史模式校验，原无正文重跑请求无需前端新增字段。
                expected = source["mode"]
            if expected and expected != mode:
                route.fulfill(status=409, json={"detail": MODE_CHANGE})
            else:
                route.fulfill(json=dict(histories[mode], id="r57-receipt", name="仅限浏览器的回执"))

        page.context.route(re.compile(r"^https?://(?!127\.0\.0\.1:)"), unexpected)
        page.route(origin + "/api/accounts", accounts)
        page.route(origin + "/api/settings", lambda r: r.fulfill(json=dict(settings, mode=mode)))
        page.route(origin + "/api/racer/**", racer)
        query = {"单卡": "?single=1", "零余额": "?zero_cu_t4=1"}.get(form, "")
        page.goto(origin + "/#/racer" + query)
        old_history = page.get_by_role("button", name=LABELS[initial] + "历史", exact=True)
        old_history.wait_for()
        self.assertIn(initial, account_reads)
        if form == "单卡":
            page.get_by_label("算力账号", exact=True).select_option(paid)
            page.get_by_label("显卡型号", exact=True).select_option("L4-24GB")
        elif form == "零余额":
            page.get_by_label("零余额账号", exact=True).select_option(zero)
        elif form == "竞速":
            # 使用正常的全池默认表单。
            page.get_by_role("button", name="启动并发抢卡", exact=True).wait_for()

        def action():
            return page.get_by_role("button", name={"单卡": "提交单次申请", "竞速": "启动并发抢卡",
                                                     "零余额": "申请一次 T4", "历史重跑": "重试"}[form], exact=True)

        def send():
            with page.expect_response(lambda r: r.request.method == "POST" and
                                      (r.url.endswith("/racer/start") or r.url.endswith("/retry"))) as sent:
                action().click()
            return sent.value.status

        def check_request(index, shown):
            path, body = calls[index]
            if form == "历史重跑":
                self.assertEqual(path, f'/api/racer/tasks/{histories[shown]["id"]}/retry')
            else:
                self.assertEqual(body.get("expected_mode"), shown, "未提交该操作当时的界面模式")
                if form == "单卡":
                    self.assertEqual((body["account_ids"], body["gpu_priority"], body["max_attempts"]),
                                     ([paid], ["L4-24GB"], 1))
                elif form == "零余额":
                    self.assertEqual((body["account_ids"], body["gpu_priority"], body["max_attempts"], body["zero_cu_t4"]),
                                     ([zero], ["T4-16GB"], 1, True))
                else:
                    self.assertTrue(body.get("gpu_priority"))

        marker = page.get_by_role("status", name="本次申请运行模式")
        shown = marker.text_content().strip() if marker.count() else None
        if switch is None:
            self.assertFalse(action().is_enabled(), "尚未取得有效运行模式时仍能提交普通申请")
            self.assertEqual(shown, "尚未确认申请模式")
            self.assertFalse(calls or rejected or errors)
            return
        if switch:
            mode = "live"
        result = send()
        if switch:
            self.assertEqual(result, 409, "陈旧页面的申请没有被模拟模式校验拒绝")
            check_request(0, initial)
            expect(page.get_by_text(MODE_CHANGE, exact=True)).to_be_visible(timeout=2000)
            expect(old_history).not_to_be_visible(timeout=2200)
            page.get_by_role("button", name=LABELS[mode] + "历史", exact=True).wait_for(timeout=1500)
            self.assertIn(mode, account_reads, "模式冲突后没有重新读取账号模式")
            self.assertIn(mode, task_reads, "模式冲突后没有重新读取新模式历史")
            expect(marker).to_have_text("真实云端申请")
            self.assertEqual(len(calls), 1, "切换模式后自动重放了申请")
            if width == 390 and form == "历史重跑":
                # 模式切换提示会短暂遮住底部的重试按钮，阅读后按正常路径关闭通知。
                notice = page.get_by_test_id("nexus-toast-stack")
                notice.get_by_role("button", name="关闭通知", exact=True).click()
                expect(notice.get_by_text(MODE_CHANGE, exact=True)).to_be_hidden()
            self.assertEqual(send(), 200)
            check_request(1, mode)
        else:
            self.assertEqual(result, 200)
            check_request(0, mode)
        if switch or form in ("单卡", "竞速"):
            self.assertEqual(shown, "演练申请" if initial == "simulation" else "真实云端申请",
                             "提交时绑定的模式应与抢卡页提示相同")
        self.assertEqual(len(calls), 2 if switch else 1)
        self.assertFalse(rejected or errors)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
