"""代理订阅并行刷新与总览状态。所有订阅请求均在浏览器拦截，不访问外部节点。"""
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


def subscriptions(overview):
    rows = [
        dict(id=key, name=name, source_type="url", enabled=True, region_count=0,
             node_count=0, healthy_node_count=0, created_at="", updated_at="")
        for key, name in (("alpha", "甲测试订阅"), ("beta", "乙测试订阅"))
    ]
    return dict(overview, subscriptions=rows, total_subscriptions=len(rows))


class ProxySubscriptionFeedbackTest(unittest.TestCase):
    def test_card_tracks_latest_sync_result(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            path = "/api/proxies/overview"
            base = subscriptions(api.get(path, headers=headers).json())
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        first, peer = (dict(row) for row in base["subscriptions"])
                        first.update(node_count=3, last_error="先前读取超时")
                        peer.update(node_count=2, last_error="乙的既有诊断")
                        count = 0
                        page.route(origin + path, lambda r: r.fulfill(json=dict(base, subscriptions=[first, peer])))
                        url = origin + "/api/proxies/subscriptions/alpha/sync"
                        def sync(route):
                            nonlocal count
                            count += 1
                            if count == 1:
                                first["last_error"] = "测试源这次暂不可用"
                                route.fulfill(status=400, json={"detail": "本次同步未完成"})
                            else:
                                first["last_error"] = None
                                route.fulfill(json=first)
                        page.route(url, sync)
                        page.goto(origin + "/#/proxies")
                        heading = page.get_by_text("甲测试订阅", exact=True)
                        card = heading.locator("../../..")
                        btn = card.get_by_role("button", name="同步", exact=True)
                        expect(card.get_by_text("先前读取超时")).to_be_visible()
                        with page.expect_response(lambda r: r.url == url and r.request.method == "POST") as failed:
                            btn.click()
                        self.assertEqual(failed.value.status, 400)
                        expect(card.get_by_text("测试源这次暂不可用")).to_be_visible(timeout=1500)
                        expect(card.get_by_text("先前读取超时")).to_have_count(0)
                        expect(card).to_contain_text("3 点")
                        with page.expect_response(lambda r: r.url == url and r.request.method == "POST") as recovered:
                            btn.click()
                        self.assertTrue(recovered.value.ok)
                        expect(card.get_by_text("测试源这次暂不可用")).to_have_count(0)
                        expect(card).to_contain_text("3 点")
                        expect(page.get_by_text("乙的既有诊断", exact=True)).to_be_visible()
                        self.assertEqual(count, 2)
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                    finally:
                        context.close()

    def test_each_sync_remains_busy_until_its_own_completion(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            path = "/api/proxies/overview"
            overview = subscriptions(api.get(path, headers=headers).json())
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.route(origin + path, lambda r: r.fulfill(json=overview))
                        pending = {}
                        base = origin + "/api/proxies/subscriptions/"
                        for sub in overview["subscriptions"]:
                            page.route(base + sub["id"] + "/sync", lambda r: pending.update({r.request.url.split("/")[-2]: r}))
                        page.goto(origin + "/#/proxies")
                        a, b = (
                            page.get_by_role("button", name="同步", exact=True).nth(0),
                            page.get_by_role("button", name="同步", exact=True).nth(1),
                        )
                        for button, key in ((a, "alpha"), (b, "beta")):
                            with page.expect_request(base + key + "/sync"):
                                button.click()
                        expect(b).to_be_disabled()
                        before = (a.is_disabled(), b.is_disabled())
                        pending["alpha"].fulfill(json=overview["subscriptions"][0])
                        expect(page.get_by_text("订阅「甲测试订阅」已同步", exact=True)).to_be_visible()
                        after_a = (a.is_disabled(), b.is_disabled())
                        pending["beta"].fulfill(status=503, json={"detail": "测试同步暂时失败"})
                        expect(page.get_by_text("同步订阅失败", exact=True)).to_be_visible()
                        expect(b).to_be_enabled()
                        self.assertEqual((before, after_a), ((True, True), (False, True)))
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                    finally:
                        context.close()

    def test_empty_state_and_cache_after_overview_failure(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            path = "/api/proxies/overview"
            empty = api.get(path, headers=headers).json()
            data = subscriptions(empty)
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        result = None

                        def respond(route):
                            if result is None:
                                route.fulfill(status=503, json={"detail": "测试概览暂时不可用"})
                            else:
                                route.fulfill(json=result)

                        page.route(origin + path, respond)
                        page.goto(origin + "/#/proxies")
                        error = page.get_by_role("alert").filter(has_text="代理节点池概览加载失败")
                        empty_state = page.get_by_text("尚未导入多国家代理订阅", exact=True)
                        expect(error).to_be_visible(timeout=7000)
                        was_empty = empty_state.is_visible()
                        result = data
                        error.get_by_role("button", name="立即重试").click()
                        expect(error).to_have_count(0)
                        first = page.get_by_text("甲测试订阅", exact=True)
                        expect(first).to_be_visible()

                        result = None
                        page.get_by_role("button", name="刷新", exact=True).click()
                        with self.subTest(state="首次失败"):
                            self.assertFalse(was_empty, "首次请求失败时误报订阅为空")
                        expect(error).to_be_visible(timeout=7000)
                        expect(first).to_be_visible()
                        result = empty
                        error.get_by_role("button", name="立即重试").click()
                        expect(empty_state).to_be_visible()
                        expect(error).to_have_count(0)
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                    finally:
                        context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
