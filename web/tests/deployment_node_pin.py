"""本地模拟两张卡的交错部署，核对置顶、换卡、取消、搜索和跨页顺序。"""

import re
import sys
import unittest
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


class DeploymentNodePinTest(unittest.TestCase):
    def test_pin_all_models_on_selected_node(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        self.verify(ctx.new_page(), origin, width)
                    finally:
                        ctx.close()

    def verify(self, page, origin, width):
        nodes = [dict(id=f"node-{name}", name=name, status="running", mode="simulation", source_type="colab",
                      gpu_type="G4", vram_total_gb=96, vram_used_gb=40, keep_alive_count=0, cu_per_hour=0)
                 for name in ("A2", "A6")]
        rows = []
        # 第 13、15 项在第二页，名称刻意不按字母排序，也不包含卡名。
        for index, suffix in enumerate("qadzbtmwrnslcpf"):
            node = nodes[int(index in (1, 4, 9, 12, 14))]
            model = ("pick-" if index in (0, 1, 6, 9, 14) else "other-") + suffix
            rows.append(dict(id=f"dep-{index}", model_name=model, recipe_name="演练模型", mode="simulation",
                             node_id=node["id"], node_name=node["name"], status="running",
                             created_at="2026-01-01T00:00:00Z", ready_at="2026-01-01T00:01:00Z"))

        blocked, errors = [], []
        page.set_default_timeout(7000)
        page.on("pageerror", lambda _: errors.append(True))

        def respond(route):
            req = route.request
            path = urlsplit(req.url).path
            if not req.url.startswith(origin + "/") or req.method != "GET":
                blocked.append(req.method)
                route.abort()
            elif path == "/api/pool/nodes":
                route.fulfill(json=dict(items=nodes, total=len(nodes), stats={"mode": "simulation"}))
            elif path == "/api/recipes/deployments":
                route.fulfill(json=dict(items=rows, total=len(rows), running_count=len(rows)))
            elif path.endswith("/live-status"):
                route.fulfill(json=dict(stage="ready", stage_label="已就绪", ready=True, recent_logs=[],
                                        deployment_id=path.split("/")[-2], mode="simulation"))
            else:
                route.continue_()

        page.route("**/*", respond)
        page.goto(origin + "/#/deployments")
        titles = page.locator("article h3[title]")
        summary = page.locator(".node-summary")
        expect(summary).to_have_count(2)
        expect(summary.get_by_role("button", name="工作台", exact=True)).to_have_count(2)

        def order(target=None, query="", number=1):
            matching = [r for r in rows if query in r["model_name"]]
            if target:
                matching = [r for r in matching if r["node_name"] == target] + [
                    r for r in matching if r["node_name"] != target]
            expected = [row["model_name"] for row in matching]
            expect(titles).to_have_text(expected[(number - 1) * 12:number * 12])
            self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
            self.assertTrue(summary.evaluate_all("list => list.every(el => el.scrollWidth <= el.clientWidth + 1)"))
            self.assertEqual(blocked, [])
            self.assertEqual(errors, [])

        buttons = {name: summary.get_by_role("button", name=re.compile(name)) for name in ("A2", "A6")}

        def pressed(target):
            for name, button in buttons.items():
                expect(button).to_have_attribute("aria-pressed", "true" if name == target else "false")

        order()
        counts = [button.count() for button in buttons.values()]
        print(f"宽度 {width}，默认首屏顺序正确，A2、A6 置顶入口 {counts}，拦截操作 {len(blocked)} 次", flush=True)
        self.assertEqual(counts, [1, 1], "在线显卡缺少可按卡名定位的模型置顶按钮")
        pressed(None)
        # 点显卡主体而非右侧按钮，也应执行同一操作。
        summary.filter(has=page.get_by_role("button", name=re.compile("A6"))).click(position={"x": 24, "y": 17})
        pressed("A6")
        order("A6")
        page.get_by_role("button", name="下一页", exact=True).click()
        order("A6", number=2)
        page.get_by_role("button", name="上一页", exact=True).click()
        order("A6")
        search = page.get_by_label("搜索模型名或承载显卡", exact=True)
        search.fill("pick-")
        order("A6", "pick-")
        buttons["A2"].click()
        pressed("A2")
        order("A2", "pick-")
        search.fill("")
        order("A2")
        buttons["A2"].press("Enter")
        pressed(None)
        order()
        page.get_by_role("button", name="下一页", exact=True).click()
        order(number=2)
        buttons["A6"].click()
        order("A6")
        pressed("A6")
        # 首页、筛选与节点数据更新都应按编号跟踪正在查看的卡。
        tabs = page.get_by_role("group", name="部署状态")
        tabs.get_by_role("button", name=re.compile("^全部")).click()
        order("A6")
        expect(tabs.get_by_role("button", name=re.compile("^全部"))).to_have_attribute("aria-pressed", "true")
        nodes[1]["vram_used_gb"] = 52
        page.get_by_role("button", name="刷新", exact=True).click()
        expect(summary.nth(1)).to_contain_text("52.0")
        pressed("A6")
        order("A6")
        nodes[1]["status"] = "stopped"
        page.get_by_role("button", name="刷新", exact=True).click()
        expect(summary).to_have_count(1)
        order()
        expect(buttons["A2"]).to_have_attribute("aria-pressed", "false")
        summary.get_by_role("button", name="工作台", exact=True).click()
        page.wait_for_url(re.compile(r"#/workbench\?nodeId=node-A2"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
