"""临时面板演练新手引导关闭失败、重复点击和迟到的进度回执。"""

import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


PATH = "/api/settings/onboarding"
STEPS = ["account", "node", "deployment", "inference"]


class OnboardingDismissalTest(unittest.TestCase):
    def test_dismissal_waits_for_saved_progress(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            for width in (1440, 390):
                ctx = login(browser, width, origin, password)
                try:
                    for case in ("失败后重试", "重复关闭", "全部完成时重复关闭", "等待勾选", "迟到的刷新"):
                        with self.subTest(width=width, case=case):
                            steps = STEPS if case == "全部完成时重复关闭" else []
                            self.assertTrue(api.patch(PATH, headers=headers, data={
                                "completed_steps": steps, "completed": bool(steps), "dismissed": False
                            }).ok)
                            page = ctx.new_page()
                            try:
                                self.verify(page, origin, case)
                                saved = api.get(PATH, headers=headers).json()
                                self.assertTrue(saved["dismissed"])
                                self.assertEqual(saved["completed_steps"], ["account"] if case == "等待勾选" else steps)
                            finally:
                                page.close()
                finally:
                    ctx.close()

    def test_restore_waits_for_dashboard_write(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            for width in (1440, 390):
                with self.subTest(width=width):
                    self.assertTrue(api.patch(PATH, headers=headers, data={"dismissed": False}).ok)
                    ctx = login(browser, width, origin, password)
                    try:
                        page = ctx.new_page()
                        page.set_default_timeout(6000)
                        pending, writes = [], []

                        def intercept(route):
                            if route.request.method == "PATCH":
                                writes.append(route.request.post_data_json["dismissed"])
                                if len(writes) == 1:
                                    pending.append((route, route.fetch()))
                                    page.evaluate("document.documentElement.dataset.heldDismiss = 'yes'")
                                    return
                            route.continue_()

                        page.route("**" + PATH, intercept)
                        page.goto(origin + "/#/dashboard")
                        guide = page.get_by_test_id("quickstart-checklist")
                        guide.get_by_role("button", name="关闭新手引导", exact=True).click()
                        expect(page.locator('html[data-held-dismiss="yes"]')).to_have_count(1)
                        page.evaluate("location.hash='/settings'")
                        button = page.get_by_role("button", name="重新展示新手引导进度条", exact=True)
                        expect(button).to_be_visible()
                        early = button.is_enabled()
                        if early:
                            button.click()
                            expect(page.get_by_text("已重新开启新手引导进度条", exact=True)).to_be_visible()
                        pending[0][0].fulfill(response=pending[0][1])
                        expect(page.get_by_text("已收起新手入门进度条", exact=True)).to_be_visible()
                        if not early:
                            button.click()
                            expect(page.get_by_text("已重新开启新手引导进度条", exact=True)).to_be_visible()
                        page.evaluate("location.hash='/dashboard'")
                        self.assertFalse(api.get(PATH, headers=headers).json()["dismissed"])
                        self.assertEqual(writes, [True, False])
                        expect(guide).to_be_visible(timeout=2500)
                        self.assertFalse(early, "总览的关闭请求仍在进行，设置页已允许提交相反操作")
                        page.reload()
                        expect(guide).to_be_visible()
                    finally:
                        ctx.close()

    def verify(self, page, origin, case):
        guide = page.get_by_test_id("quickstart-checklist")
        close = guide.get_by_role("button", name="关闭新手引导", exact=True)
        check = guide.get_by_role("button", name="1. 连接算力来源", exact=True)
        toast = page.get_by_test_id("nexus-toast-stack")
        success = toast.get_by_text("已收起新手入门进度条", exact=True)
        writes = []
        held = []

        def intercept(route):
            if route.request.method == "PATCH":
                writes.append(route.request.post_data_json)
                if case == "失败后重试" and len(writes) == 1:
                    route.fulfill(status=503, json={"detail": "演练保存失败"})
                    return
                if "重复关闭" in case:
                    held.append((route, None))
                    page.evaluate("document.documentElement.dataset.guideHeld = '1'")
                    return
                if case == "等待勾选" and len(writes) == 1:
                    # 先让演练服务落库，稍后才把真实回执送回浏览器。
                    held.append((route, route.fetch()))
                    page.evaluate("document.documentElement.dataset.guideHeld = '1'")
                    return
            elif case == "迟到的刷新" and not held:
                held.append((route, route.fetch()))
                page.evaluate("document.documentElement.dataset.guideHeld = '1'")
                return
            route.continue_()

        def release():
            route, response = held.pop(0)
            with page.expect_response(lambda r: r.url == origin + PATH and r.request.method == route.request.method):
                if response is None:
                    route.continue_()
                else:
                    route.fulfill(response=response)
            page.evaluate("() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))")

        page.goto(origin + "/#/dashboard")
        expect(close).to_be_visible()
        page.route("**" + PATH, intercept)
        marker = page.locator('html[data-guide-held="1"]')
        if case == "失败后重试":
            close.click()
            expect(toast.get_by_text("更新新手引导进度失败", exact=True)).to_be_visible()
            expect(close).to_be_enabled()
            self.assertEqual(success.count(), 0, "关闭失败仍显示已收起")
            close.click()
        elif "重复关闭" in case:
            close.dblclick()
            marker.wait_for(state="attached")
            disabled = close.is_disabled()
            premature = success.count()
            while held:
                release()
            self.assertEqual(len(writes), 1, "一次双击发出多次保存")
            self.assertTrue(disabled, "关闭请求尚未完成就能再次提交")
            self.assertEqual(premature, 0, "尚未收到回执就提示成功")
        elif case == "等待勾选":
            check.click()
            marker.wait_for(state="attached")
            if close.is_enabled():
                close.click()
                expect(guide).to_have_count(0)
            release()
            self.assertEqual(len(writes), 1, "勾选回执未到时又提交了关闭请求")
            expect(check).to_have_attribute("aria-pressed", "true")
            expect(close).to_be_enabled()
            close.click()
        elif case == "迟到的刷新":
            page.clock.install()
            page.clock.fast_forward(65_000)
            page.evaluate("window.dispatchEvent(new Event('visibilitychange'))")
            marker.wait_for(state="attached")
            close.click()
            expect(guide).to_have_count(0)
            release()
        expect(success).to_be_visible()
        expect(guide).to_have_count(0, timeout=900)
        self.assertEqual(sum(bool(patch.get("dismissed")) for patch in writes), 2 if case == "失败后重试" else 1)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
