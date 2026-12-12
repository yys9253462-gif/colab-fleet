"""用同一演练会话的两个 Chromium 标签核对星标合并、删除与存储受限。"""
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


KEY = "nexus_v2_playground_starred_tasks"
ENDPOINT = "/api/gateway/playground/tasks"
ADD, REMOVE = "星标收藏置顶", "取消收藏"

# 只干预收藏键。暂停事件模拟后台标签尚未收到另一标签的更新。
OBSERVE = """
    const key = 'nexus_v2_playground_starred_tasks';
    window.starWrites = 0;
    addEventListener('storage', event => {
        if (window.delayStars && event.key === key) event.stopImmediatePropagation();
    }, true);
    for (const op of ['getItem', 'setItem']) {
        const original = Storage.prototype[op];
        Storage.prototype[op] = function(name, ...args) {
            if (name === key) {
                if (window.denyStars === 'all' || (window.denyStars === 'write' && op === 'setItem'))
                    throw new DOMException('演练存储受限', 'SecurityError');
                if (op === 'setItem') window.starWrites++;
            }
            return original.call(this, name, ...args);
        };
    }
"""


def row(page, label):
    return page.get_by_text("提示词：合成记录" + label, exact=True).locator("xpath=../..")


def click(page, label, title=ADD):
    row(page, label).get_by_title(title, exact=True).click(timeout=2500)
    if title in (ADD, REMOVE):
        check(page, label, REMOVE if title == ADD else ADD)


def check(page, label, title):
    expect(row(page, label).get_by_title(title, exact=True)).to_be_visible(timeout=1800)


def stored(page):
    return page.evaluate("key => JSON.parse(localStorage.getItem(key) || '[]')", KEY)


class PlaygroundStarSync(unittest.TestCase):
    def test_two_tabs(self):
        for width in (1440, 390):
            with simulation(BINARY) as (origin, password, browser, api, headers, _):
                ids = []
                for label in ("甲", "乙"):
                    res = api.post(ENDPOINT, headers=headers, data={
                        "task_type": "chat", "model": "demo-model", "prompt": "合成记录" + label})
                    self.assertTrue(res.ok)
                    ids.append(res.json()["id"])
                ctx = login(browser, width, origin, password)
                try:
                    for scenario in ("同步与撤销", "事件迟到时合并", "同时收藏同一项", "读写受限", "只读存储", "删除回执迟到"):
                        with self.subTest(width=width, scenario=scenario):
                            self.run_case(ctx, origin, ids, scenario)
                finally:
                    ctx.close()

    def run_case(self, ctx, origin, ids, scenario):
        first, second = ids
        a, b = ctx.new_page(), ctx.new_page()
        errors = []
        try:
            a.goto(origin + "/api/health")
            initial = [first] if scenario == "删除回执迟到" else []
            a.evaluate("([key, initial]) => localStorage.setItem(key, JSON.stringify(initial))", [KEY, initial])
            for page in (a, b):
                page.on("pageerror", lambda err: errors.append(str(err)))
                page.add_init_script(OBSERVE)
                page.goto(origin + "/#/playground?tab=chat&model=demo-model")
                check(page, "甲", REMOVE if initial else ADD)
                check(page, "乙", ADD)

            if scenario == "同步与撤销":
                click(a, "甲")
                check(b, "甲", REMOVE)
                click(b, "乙")
                check(a, "乙", REMOVE)
                b.get_by_role("button", name="收藏", exact=True).click()
                click(a, "甲", REMOVE)
                expect(row(b, "甲")).to_have_count(0, timeout=1800)
                check(b, "乙", REMOVE)
                self.assertEqual(stored(a), [second])
                self.assertEqual([p.evaluate("starWrites") for p in (a, b)], [2, 1], "收到事件不应回写")
                a.evaluate("key => localStorage.removeItem(key)", KEY)
                expect(row(b, "乙")).to_have_count(0, timeout=1800)
                self.assertEqual(b.evaluate("starWrites"), 1)
            elif scenario in ("事件迟到时合并", "同时收藏同一项"):
                for page in (a, b):
                    page.evaluate("window.delayStars = true")
                click(a, "甲")
                check(a, "甲", REMOVE)
                check(b, "甲", ADD)
                click(b, "乙" if scenario == "事件迟到时合并" else "甲")
                if scenario == "同时收藏同一项":
                    self.assertEqual(stored(b), [first])
                    click(a, "甲", REMOVE)
                    click(b, "甲", REMOVE)
                    self.assertEqual(stored(b), [])
                else:
                    self.assertEqual(stored(b), [second, first], "乙不应覆盖已收藏的甲")
                    click(a, "甲", REMOVE)
                    self.assertEqual(stored(a), [second], "撤销甲不应清空乙")
                    b.reload()
                    check(b, "甲", ADD)
                    check(b, "乙", REMOVE)
            elif scenario in ("读写受限", "只读存储"):
                a.evaluate("value => window.denyStars = value", "all" if scenario == "读写受限" else "write")
                click(a, "甲")
                click(a, "乙")
                check(a, "甲", REMOVE)
                check(a, "乙", REMOVE)
                click(a, "甲", REMOVE)
                check(a, "甲", ADD)
                check(a, "乙", REMOVE)
                self.assertEqual(stored(b), [])
            else:
                a.evaluate("window.delayStars = true")
                target = origin + ENDPOINT + "/" + first
                held = []
                a.route(target, lambda route: held.append(route))
                click(a, "甲", "删除记录")
                with a.expect_request(lambda req: req.url == target and req.method == "DELETE"):
                    a.get_by_role("button", name="确认删除", exact=True).click()
                # 本机服务已删除甲，先暂扣浏览器回执，让另一标签在此期间收藏乙。
                reply = held[0].fetch()
                self.assertTrue(reply.ok)
                click(b, "乙")
                self.assertEqual(stored(b), [second, first])
                held[0].fulfill(response=reply)
                expect(row(a, "甲")).to_have_count(0)
                expect(a.get_by_role("button", name="确认删除", exact=True)).to_have_count(0)
                self.assertEqual(stored(a), [second], "迟到的删除回执不应清空乙")
                check(a, "乙", REMOVE)
                check(b, "乙", REMOVE)
            self.assertEqual(errors, [])
            for page in (a, b):
                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
        finally:
            a.close()
            b.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
