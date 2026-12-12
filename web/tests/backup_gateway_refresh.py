"""在同一标签恢复演练快照，核对恢复前打开的网关页及迟到的旧读取。"""

import json
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


GATEWAY = "/api/gateway/config"
BACKUP = "/api/system/backup"


class BackupGatewayRefreshTest(unittest.TestCase):
    def test_gateway_after_restore(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for delayed in (False, True):
                        with self.subTest(width=width, delayed=delayed):
                            page = context.new_page()
                            try:
                                self.verify(page, origin, api, headers, width, delayed)
                            finally:
                                page.close()
                finally:
                    context.close()

    def verify(self, page, origin, api, headers, width, delayed):
        page.set_default_timeout(6000)
        snapshot = api.get(BACKUP, headers=headers)
        self.assertTrue(snapshot.ok)
        data = snapshot.json()
        settings = data["gateway_config"]
        previous = settings["timeout_seconds"]
        expected = previous + 11
        settings["timeout_seconds"] = expected
        held, reads = [], []

        def gateway(route):
            reads.append(route.request.method)
            if delayed and len(reads) == 1:
                # 从演练服务取得真实旧快照，仅推迟浏览器收到这份结果的时间。
                held.append((route, route.fetch()))
                page.evaluate("document.documentElement.dataset.oldGatewayHeld = 'yes'")
            else:
                route.continue_()

        page.route(origin + GATEWAY, gateway)
        page.goto(origin + "/#/settings")
        tab = page.get_by_role("tab", name="网关", exact=True)
        tab.click()
        timeout = page.get_by_text("转发默认超时", exact=False).locator("..").get_by_role("spinbutton")
        if delayed:
            page.locator('html[data-old-gateway-held="yes"]').wait_for(state="attached")
            self.assertEqual(held[0][1].json()["timeout_seconds"], previous)
        else:
            expect(timeout).to_have_value(str(previous))
        page.get_by_role("tab", name="备份与迁移", exact=True).click()
        panel = page.locator("section").filter(has=page.get_by_role("heading", name="导入备份并原子恢复"))
        panel.locator("textarea").fill(json.dumps(data, ensure_ascii=False))
        panel.get_by_role("button", name="确认并原子恢复上方配置快照").click()
        dialog = page.get_by_role("dialog", name="确认原子恢复脱敏配置快照")
        dialog.get_by_role("checkbox").check()
        with page.expect_response(lambda r: r.url == origin + BACKUP and r.request.method == "POST") as sent:
            dialog.get_by_role("button", name="确认执行原子恢复").click()
        self.assertTrue(sent.value.ok)
        expect(dialog).to_be_hidden()
        current = api.get(GATEWAY, headers=headers)
        self.assertTrue(current.ok)
        saved = current.json()["timeout_seconds"]
        self.assertEqual(saved, expected)
        if delayed:
            route, response = held.pop()
            route.fulfill(response=response)
            page.evaluate("() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))")
        tab.click()
        try:
            expect(timeout).to_have_value(str(saved), timeout=2400)
        finally:
            print(f"宽度 {width}，延迟读取 {delayed}，恢复前 {previous}，服务端 {saved}，"
                  f"页面 {timeout.input_value()}，浏览器网关读取 {reads.count('GET')} 次", flush=True)
        self.assertEqual(reads.count("PATCH"), 0)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
