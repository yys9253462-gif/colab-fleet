"""回放在线卡探针及历史记录，在隔离浏览器中核对隐私显示和复制内容。"""

import re
import sys
import unittest
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


GPU = "G4-Blackwell-96GB"
PRIVATE = re.compile("演练甲号|演练乙号|演练丙号|历史卡名|远端用户名|203\\.0\\.113\\.40")


class DeploymentPrivacyTest(unittest.TestCase):
    def test_online_and_reopen(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                for entry in ("探活", "重开", "配方"):
                    with self.subTest(width=width, entry=entry):
                        ctx = login(browser, width, origin, password)
                        try:
                            self.verify(ctx.new_page(), origin, entry)
                        finally:
                            ctx.close()

    def verify(self, page, origin, entry):
        nodes = [dict(id=f"node-{i}", name=f"竞速胜出 {GPU}（{alias}）", gpu_type=GPU, account_alias=alias,
                      status="running", mode="simulation", source_type="colab", vram_total_gb=96, vram_used_gb=12,
                      gpu_util_percent=0, cu_per_hour=0, keep_alive_count=0, ssh_user="远端用户名")
                 for i, alias in enumerate(["演练甲号", "演练乙号", "演练丙号"])]
        saved = ["选定目标显卡：历史卡名（G4，总显存 96 GB）", "CUDA out of memory 历史卡名"]
        rows = [dict(id=f"dep-{i}", node_id=node["id"], node_name="历史卡名", mode="simulation", logs=saved,
                     status="running" if i == 0 else "starting", model_name=f"example/demo-{i}", recipe_name="演练模型",
                     created_at="2026-01-01T00:00:00Z", ready_at="2026-01-01T00:00:20Z", elapsed_seconds=20)
                for i, node in enumerate(nodes[:2])]
        recent, errors, writes = [], [], []

        def respond(route):
            req = route.request
            path = urlsplit(req.url).path
            if not req.url.startswith(origin + "/"):
                route.abort()
            elif path == "/api/recipes/vram-matrix":
                route.fulfill(json=dict(required_vram_gb=8, estimated_disk_gb=10, tiers=[], input=req.post_data_json,
                                       breakdown=dict(weights_gb=6, kv_cache_gb=1, runtime_overhead_gb=1),
                                       node_capacities=[dict(node_id=n["id"], total_vram_gb=96, occupied_vram_gb=0,
                                                             active_deployments=0) for n in nodes]))
            elif req.method != "GET":
                writes.append(path)
                route.abort()
            elif path == "/api/pool/nodes":
                route.fulfill(json=dict(items=nodes, total=3))
            elif path == "/api/recipes/deployments":
                route.fulfill(json=dict(items=rows, total=2, running_count=2))
            elif path.endswith("/live-status"):
                dep_id = path.split("/")[-2]
                online = dep_id == "dep-0"
                route.fulfill(json=dict(deployment_id=dep_id, mode="simulation", ready=False, process_alive=True,
                                        stage="starting", stage_label="启动中", ready_at=rows[0]["ready_at"],
                                        hint="本次探针暂未就绪" if online else "排查演练乙号",
                                        recent_logs=["Compiling: 100% | 50/50"] if online else recent))
            else:
                route.continue_()

        page.add_init_script("""
            localStorage.setItem("nexus_v2_privacy", "1");
            Object.defineProperty(navigator, "clipboard", {value: {
                writeText: async text => {window.clip = text;}
            }});
        """)
        page.route("**/*", respond)
        page.on("pageerror", lambda e: errors.append(type(e).__name__))
        page.set_default_timeout(5000)
        page.goto(origin + "/#/deployments")
        cards = page.locator("article.deployment")
        expect(cards).to_have_count(2)
        names = page.locator(".node-summary .node-name strong")
        expect(names).to_have_count(3)
        labels = names.all_text_contents()
        panel = page.get_by_role("dialog")

        def check_logs(container, copy):
            lines = container.locator(".whitespace-pre-wrap.break-all")
            expect(lines).to_have_count(len(recent or saved))
            page.evaluate("window.clip = null")
            container.get_by_role("button", name=copy, exact=True).click()
            self.assertEqual(page.evaluate("window.clip"), "\n".join(lines.all_text_contents()))
            self.assertNotRegex(page.evaluate("window.clip"), PRIVATE)
            self.assertNotRegex(container.inner_html(), PRIVATE)

        if entry == "探活":
            card = cards.filter(has_text="example/demo-0")
            card.get_by_role("button", name="实时日志", exact=True).click()
            expect(card).to_contain_text("Compiling: 100%")
            expect(card.get_by_test_id("startup-progress")).to_have_count(0, timeout=1000)
            expect(card).not_to_contain_text("编译引擎")
            expect(card).to_contain_text("启动耗时")
        elif entry == "重开":
            card = cards.filter(has_text="example/demo-1")
            card.get_by_role("button", name="实时日志", exact=True).click()
            check_logs(card, "复制模型实时日志")
            for _ in range(2):
                card.get_by_role("button", name="查看部署进度", exact=True).click()
                expect(panel).to_contain_text(labels[1])
                check_logs(panel, "复制模型启动日志")
                panel.get_by_role("button", name="关闭弹窗", exact=True).click()
            recent.append("CUDA out of memory 演练乙号 远端用户名 203.0.113.40")
            card.get_by_role("button", name="刷新日志", exact=True).click()
            expect(card).not_to_contain_text("选定目标显卡")
            check_logs(card, "复制模型实时日志")
            toggle = page.get_by_title(re.compile(".*隐私.*")).filter(visible=True).first
            toggle.click()
            expect(card).to_contain_text(recent[0])
            toggle.click()
            expect(card).not_to_contain_text(recent[0])
        else:
            self.assertEqual(len(set(labels)), 3)
            self.assertTrue(all(GPU in label for label in labels))
            page.get_by_role("button", name="去挑模型", exact=False).click()
            guide = page.get_by_label("选择参考在线显卡")
            expect(guide).to_have_value("node-2")
            expect(guide).to_have_attribute("title", re.compile(re.escape(labels[2])))
            self.assertNotRegex(page.locator("body").inner_html(), PRIVATE)
            page.get_by_placeholder(re.compile("^搜模型名")).fill("Kokoro-82M")
            expect(page.locator("h3[title]")).to_have_count(1)
            page.get_by_role("button", name="一键部署", exact=True).click()
            target = panel.get_by_label(re.compile("目标算力节点"))
            expect(target).to_have_value("node-2")
            for label in labels:
                expect(target).to_contain_text(label)
            self.assertNotRegex(panel.inner_html(), PRIVATE)
        self.assertEqual(writes, [])
        self.assertEqual(errors, [])
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
