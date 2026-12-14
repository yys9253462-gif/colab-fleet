"""告警通道改名、旧数据及保存回执。使用本地演练库和 example.invalid 空投递地址。"""
import hashlib
import json
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


def reopen_during_save(page, origin):
    """保存时弹窗锁定。通过同页深链离开告警分组再返回，保留原页面尚未送达的 PATCH。"""
    dialog = page.get_by_role("dialog")
    expect(dialog.get_by_role("button", name="取消", exact=True)).to_be_disabled()
    expect(dialog.get_by_role("button", name="关闭弹窗", exact=True)).to_be_disabled()
    page.keyboard.press("Escape")
    expect(dialog).to_be_visible()
    page.goto(origin + "/#/settings")
    dialog.wait_for(state="hidden")
    page.get_by_role("tab", name="告警通知", exact=True).click()
    page.get_by_role("button", name="新增告警通道", exact=True).click()
    expect(dialog.get_by_label("通道名称", exact=True)).to_have_value("")


def store_items(data):
    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as conn:
        row = conn.execute("SELECT value_json FROM system_settings WHERE key='webhooks'").fetchone()
        return json.loads(row[0])


def put_fixture(data, rows):
    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as conn, conn:
        conn.execute("UPDATE system_settings SET value_json=? WHERE key='webhooks'", (json.dumps(rows),))


def fingerprints(data):
    return {tuple(row["events"]): hashlib.sha256(row["url_encrypted"].encode()).digest()
            for row in store_items(data)}


def seed(api, headers, data, legacy):
    rows = [dict(id="fixture-" + marker, name="演练同名" if legacy else "演练" + label, channel="generic",
                 url="https://example.invalid/fixture/" + marker, events=[marker], enabled=False)
            for marker, label in (("node_lost", "甲"), ("balance_low", "乙"))]
    result = api.patch("/api/settings", data={"webhooks": rows}, headers=headers)
    assert result.ok, "无法初始化合成演练通道"
    if legacy:
        plain = store_items(data)
        for row in plain:
            row.pop("id", None)
        put_fixture(data, plain)
    return fingerprints(data)


class AlertChannelDraftTest(unittest.TestCase):
    def test_channel_edit_ownership(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("正常改名", "旧同名改名", "旧同名重排", "保存失败重试", "保存后继续编辑",
                                 "新增后继续编辑", "新增回执两条同名", "继续编辑后旧失败", "旧成功与新弹窗", "旧失败与新弹窗"):
                        with self.subTest(width=width, case=case):
                            before = seed(api, headers, data, case.startswith("旧同名"))
                            page = context.new_page()
                            try:
                                self.check(page, origin, api, headers, data, case, before)
                            finally:
                                page.close()
                finally:
                    context.close()
        self.assertFalse(Path(data).exists())

    def check(self, page, origin, api, headers, data, case, before):
        page.set_default_timeout(6000)
        calls, pending, deliveries, errors = [], [], [], []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)
        endpoint = origin + "/api/settings"
        def capture(route):
            if route.request.method == "PATCH":
                calls.append(route.request.post_data_json)
                if len(calls) == 1:
                    if case == "保存失败重试":
                        route.fulfill(status=503, json={"detail": "演练设置稍后可写"})
                        return
                    if late:
                        pending.append(route)
                        return
            route.continue_()

        def block_dispatch(route):
            deliveries.append(True)
            route.abort()

        page.route(endpoint, capture)
        page.route(endpoint + "/webhooks/test", block_dispatch)
        page.route("https://example.invalid/**", block_dispatch)
        page.goto(origin + "/#/settings?tab=alerts")
        dialog = page.get_by_role("dialog")
        edit = page.get_by_role("button", name="编辑", exact=True)
        add = page.get_by_role("button", name="新增告警通道", exact=True)
        name = dialog.get_by_label("通道名称", exact=True)
        url = dialog.locator('input[type="url"]')
        commit = dialog.locator('button[type="submit"]')
        late = case in ("保存后继续编辑", "新增后继续编辑", "新增回执两条同名", "继续编辑后旧失败", "旧成功与新弹窗", "旧失败与新弹窗")
        if case.startswith("新增"):
            add.click()
            url.fill("https://example.invalid/fixture/new")
            dialog.get_by_role("checkbox").uncheck()
        else:
            edit.nth(1).click()
        name.fill("乙新名称")
        expected_name = "乙新名称"

        def wait_saved():
            with page.expect_response(lambda r: r.url == endpoint and r.request.method == "PATCH") as result:
                commit.click()
            self.assertTrue(result.value.ok, "保存失败")
            dialog.wait_for(state="hidden")

        if case == "旧同名重排":
            put_fixture(data, list(reversed(store_items(data))))
            page.clock.install()
            page.clock.fast_forward(16_000)
            with page.expect_response(lambda r: r.url == endpoint and r.request.method == "GET"):
                page.evaluate("window.dispatchEvent(new Event('visibilitychange'))")
        if case == "保存失败重试":
            with page.expect_response(lambda r: r.url == endpoint and r.status == 503):
                commit.click()
            dialog.get_by_role("alert").wait_for()
            self.assertEqual(name.input_value(), expected_name)
            self.assertEqual(before, fingerprints(data))
        if late:
            with page.expect_request(lambda r: r.url == endpoint and r.method == "PATCH"):
                commit.click()
            same_editor = "新弹窗" not in case
            if same_editor:
                name.fill("乙继续编辑")
            else:
                reopen_during_save(page, origin)
                name.fill("新建草稿")
                url.fill("https://example.invalid/fixture/new")
                dialog.get_by_role("checkbox").uncheck()
            with page.expect_response(lambda r: r.url == endpoint and r.request.method == "PATCH"):
                if case in ("旧失败与新弹窗", "继续编辑后旧失败"):
                    pending[0].fulfill(status=503, json={"detail": "上一编辑暂时无法保存"})
                elif case == "新增回执两条同名":
                    mine = api.patch("/api/settings", headers=headers, data=calls[0])
                    self.assertTrue(mine.ok)
                    current = mine.json()["webhooks"]
                    current.append(dict(name="乙新名称", channel="generic", enabled=False,
                                        url="https://example.invalid/fixture/concurrent"))
                    both = api.patch("/api/settings", headers=headers, data={"webhooks": current})
                    self.assertTrue(both.ok)
                    pending[0].fulfill(json=both.json())
                else:
                    pending[0].continue_()
            page.evaluate("""async () => {
                await new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)));
                await Promise.all(document.getAnimations().filter(a => a.effect.getTiming().iterations === 1)
                    .map(a => a.finished.catch(() => {})));
            }""")
            self.assertTrue(dialog.is_visible(), "之前的保存回执关闭了当前草稿")
            if case == "新增回执两条同名":
                self.assertEqual(name.input_value(), "乙继续编辑")
                dialog.get_by_role("alert").wait_for()
                if commit.is_enabled():
                    commit.click()
                self.assertEqual(len(calls), 1, "目标不唯一时提交了整张列表")
                self.assertEqual(len(api.get("/api/settings", headers=headers).json()["webhooks"]), 4)
                self.assertFalse(deliveries or errors)
                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                return
            self.assertFalse(dialog.get_by_role("alert").is_visible(), "旧保存失败写进了新的草稿")
            self.assertEqual(name.input_value(), "乙继续编辑" if same_editor else "新建草稿")
            if case in ("保存后继续编辑", "继续编辑后旧失败"):
                expected_name = "乙继续编辑"
            elif case in ("旧失败与新弹窗", "新增后继续编辑"):
                expected_name = "演练乙"
        wait_saved()
        page.reload()
        edit.first.wait_for()
        rows = api.get("/api/settings", headers=headers).json()["webhooks"]
        old_rows = {tuple(item["events"]): item for item in rows if item.get("events")}
        self.assertEqual(old_rows[("node_lost",)]["name"], "演练同名" if case.startswith("旧同名") else "演练甲")
        self.assertEqual(old_rows[("balance_low",)]["name"], expected_name)
        self.assertFalse(any(row["enabled"] for row in rows))
        if "新弹窗" in case:
            self.assertEqual(len([v for v in rows if v["name"] == "新建草稿"]), 1)
        if case == "新增后继续编辑":
            self.assertEqual(len(rows), 3, "首次新增成功后再次保存错误地新建了另一条通道")
            self.assertEqual(len([v for v in rows if v["name"] == "乙继续编辑"]), 1)
        after = fingerprints(data)
        self.assertTrue(all(after[k] == v for k, v in before.items()), "通道改名后合成回调地址的原密文被替换或串用")
        self.assertFalse(deliveries, "不应执行通知派发")
        self.assertFalse([e for e in errors if "the server responded with a status of 503" not in e])
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
