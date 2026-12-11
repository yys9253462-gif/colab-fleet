"""用本地声明回执验证有效地址、加载错误和各类客户端示例。"""
import json
import re
import sys
import unittest

from playwright.sync_api import expect
from browser_simulation import login, simulation


class MCPEndpointStateTest(unittest.TestCase):
    def test_copy_uses_available_endpoint(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                ctx = login(browser, width, origin, password)
                try:
                    for case in ("加载中", "首次失败", "相对地址", "有效声明", "刷新失败"):
                        with self.subTest(width=width, case=case):
                            page = ctx.new_page()
                            try:
                                self.check(page, origin, case)
                            finally:
                                page.close()
                finally:
                    ctx.close()

    def check(self, page, origin, case):
        page.add_init_script("""Object.defineProperty(navigator, 'clipboard', {value: {
            writeText: async value => { window.localCopied = value; }
        }});""")
        requested = []
        direct = "http://127.0.0.1:18765/mcp"
        def serve(route):
            requested.append(route)
            if case == "加载中" and len(requested) == 1:
                return
            if case == "首次失败" or case == "刷新失败" and len(requested) > 1:
                route.fulfill(status=503, json={"detail": "演练声明暂时不可用"})
            else:
                route.fulfill(json={"endpoint": "/mcp" if case == "相对地址" else direct,
                                    "protocol_version": "2025-03-26", "tools": []})

        page.route("**/api/mcp/snippet", serve)
        page.goto(origin + "/#/settings?tab=gateway")
        panel = page.locator("section").filter(has=page.get_by_role("heading", name=re.compile("原生智能体协议")))
        addr = panel.get_by_role("button", name="复制智能体接入地址", exact=True)
        expect(addr).to_be_visible()
        local = panel.get_by_role("button", name="本机直连", exact=True)
        errors = []
        page.on("pageerror", lambda exc: errors.append(str(exc)))
        if case in ("有效声明", "刷新失败"):
            local.click()
            target = direct
        else:
            target = origin + "/mcp"
            if local.is_visible():
                local.click()
        if case == "刷新失败":
            panel.get_by_role("button", name="刷新声明", exact=True).click()
        addr.click()
        page.wait_for_function("typeof window.localCopied === 'string'")
        self.assertEqual(page.evaluate("window.localCopied"), target, "复制地址应包含实际服务的协议与主机")
        if case in ("首次失败", "刷新失败"):
            expect(panel.get_by_role("alert")).to_contain_text("演练声明暂时不可用")
        if case == "相对地址":
            expect(local).to_have_count(0)
        if case == "加载中":
            requested[0].fulfill(json={"endpoint": direct, "protocol_version": "2025-03-26", "tools": []})
            local.click()
            target = direct
        if case == "首次失败":
            page.unroute("**/api/mcp/snippet", serve)
            page.route("**/api/mcp/snippet", lambda r: r.fulfill(json={
                "endpoint": direct, "protocol_version": "2025-03-26", "tools": []}))
            panel.get_by_role("button", name="立即重试").click()
            local.click()
            target = direct
            expect(panel.get_by_role("alert")).to_have_count(0)
        for client in ("Cursor 编辑器", "Claude 桌面端", "Windsurf 编辑器", "Cherry Studio", "通用流式协议"):
            panel.get_by_role("button", name=client, exact=True).click()
            config = json.loads(panel.locator("pre").inner_text())["mcpServers"]["colab-nexus"]
            self.assertTrue(target in [config.get("url"), config.get("serverUrl"), config.get("baseUrl")] or
                            target in config.get("args", []), "客户端配置中的端点与页面不一致")
        self.assertEqual(errors, [])
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
