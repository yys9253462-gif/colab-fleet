"""验证从其他页面首次唤出隐藏路线图，以及请求消费后的关闭、刷新和读错恢复。"""
import sys
import unittest
from contextlib import contextmanager
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


PATH = "/api/settings/onboarding"


@contextmanager
def hidden_workspace(binary, width):
    with simulation(binary) as (origin, password, browser, api, headers, _):
        assert api.patch(PATH, headers=headers, data={"dismissed": True, "current_step": 3}).ok
        context = login(browser, width, origin, password)
        try:
            yield context, origin, lambda: api.get(PATH, headers=headers).json()
        finally:
            context.close()


def switch(page, route):
    page.evaluate("route => location.hash=route", route)
    page.wait_for_url("**/#" + route)


def check_saved(test, read, dismissed):
    state = read()
    test.assertEqual(state["dismissed"], dismissed)
    test.assertEqual(state["current_step"], 3)
    test.assertEqual(state["completed_steps"], [])


class OnboardingRevealTest(unittest.TestCase):
    def test_cross_page_click_is_consumed_once(self):
        with hidden_workspace(BINARY, 1440) as (context, origin, read):
            peer = context.new_page()
            peer.goto(origin + "/#/dashboard")
            page = context.new_page()
            writes = []
            page.on("request", lambda r: writes.append(r.post_data_json) if r.method == "PATCH" and urlsplit(r.url).path == PATH else None)
            page.goto(origin + "/#/accounts")
            page.get_by_role("button", name="上手进度 0/4", exact=True).click()
            page.wait_for_url("**/#/dashboard")
            guide = page.get_by_test_id("quickstart-checklist")
            expect(guide).to_be_visible(timeout=2400)
            expect(guide.get_by_role("button", name="折叠步骤详情")).to_have_attribute("aria-expanded", "true")
            check_saved(self, read, False)
            with peer.expect_response(lambda r: r.request.method == "GET" and urlsplit(r.url).path == PATH and r.ok):
                peer.reload()
            expect(peer.get_by_test_id("quickstart-checklist")).to_be_visible()
            guide.get_by_title("不再自动显示此入门进度条").click()
            expect(guide).to_have_count(0)
            check_saved(self, read, True)
            switch(page, "/accounts")
            switch(page, "/dashboard")
            expect(page.get_by_role("button", name="上手进度 0/4", exact=True)).to_be_visible()
            expect(guide).to_have_count(0)
            with page.expect_response(lambda r: r.request.method == "GET" and urlsplit(r.url).path == PATH and r.ok):
                page.reload()
            with peer.expect_response(lambda r: r.request.method == "GET" and urlsplit(r.url).path == PATH and r.ok):
                peer.reload()
            expect(guide).to_have_count(0)
            expect(peer.get_by_test_id("quickstart-checklist")).to_have_count(0)
            check_saved(self, read, True)
            self.assertEqual([r["dismissed"] for r in writes], [False, True])

    def test_read_error_waits_for_confirmed_hidden_state(self):
        with hidden_workspace(BINARY, 1440) as (context, origin, read):
            page = context.new_page()
            writes = []
            unreadable = True
            def serve(route):
                if route.request.method == "GET" and unreadable:
                    route.fulfill(status=503, json={"detail":"演练进度读取中断"})
                else:
                    if route.request.method == "PATCH":
                        writes.append(route.request.post_data_json)
                    route.continue_()
            page.route("**" + PATH, serve)
            page.goto(origin + "/#/accounts")
            page.get_by_role("button", name="上手指南", exact=True).click()
            page.wait_for_url("**/#/dashboard")
            error = page.get_by_role("alert").filter(has_text="新手引导读取失败")
            expect(error).to_be_visible(timeout=5000)
            expect(page.get_by_test_id("quickstart-checklist")).to_have_count(0)
            check_saved(self, read, True)
            self.assertEqual(writes, [])
            unreadable = False
            error.get_by_role("button", name="立即重试").click()
            expect(page.get_by_test_id("quickstart-checklist")).to_be_visible(timeout=2500)
            check_saved(self, read, False)
            self.assertEqual(writes, [{"dismissed":False}])

    def test_leaving_during_failed_read_discards_old_click(self):
        with hidden_workspace(BINARY, 1440) as (context, origin, read):
            page = context.new_page()
            writes = []
            page.on("request", lambda r: writes.append(r.post_data_json) if r.method == "PATCH" and urlsplit(r.url).path == PATH else None)
            def fail_read(route):
                if route.request.method == "GET":
                    route.fulfill(status=503, json={"detail":"演练进度读取中断"})
                else:
                    route.continue_()
            page.route("**" + PATH, fail_read)
            page.goto(origin + "/#/accounts")
            page.get_by_role("button", name="上手指南", exact=True).click()
            expect(page.get_by_role("alert").filter(has_text="新手引导读取失败")).to_be_visible(timeout=5000)
            switch(page, "/accounts")
            page.unroute("**" + PATH, fail_read)
            with page.expect_response(lambda r: r.request.method == "GET" and urlsplit(r.url).path == PATH and r.ok):
                switch(page, "/dashboard")
            expect(page.get_by_role("button", name="上手进度 0/4", exact=True)).to_be_visible()
            expect(page.get_by_test_id("quickstart-checklist")).to_have_count(0)
            self.assertEqual(writes, [])
            check_saved(self, read, True)

    def test_mobile_restores_from_settings(self):
        with hidden_workspace(BINARY, 390) as (context, origin, read):
            page = context.new_page()
            page.goto(origin + "/#/settings")
            restore = page.get_by_role("button", name="重新展示新手引导进度条", exact=True)
            with page.expect_response(lambda r: r.request.method == "PATCH" and urlsplit(r.url).path == PATH and r.ok):
                restore.click()
            switch(page, "/dashboard")
            expect(page.get_by_test_id("quickstart-checklist")).to_be_visible()
            check_saved(self, read, False)
            self.assertTrue(page.evaluate("document.documentElement.scrollWidth<=innerWidth"))


if __name__=="__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
