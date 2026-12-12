"""只读合成部署列表与探针，验证关窗及刷新页面后仍能查看同一部署进度。"""

import re
import sys
import unittest
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


LIST = "/api/recipes/deployments"
PROBE = LIST + "/dep-starting/live-status"
OPEN = "查看部署进度"


class DeploymentProgressReopenTest(unittest.TestCase):
    def test_reopen_existing_deployment(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        self.verify(ctx.new_page(), origin, width)
                    finally:
                        ctx.close()

    def verify(self, page, origin, width):
        percent = 37
        writes, errors, probes = [], [], []
        stage = "downloading"
        deps = [dict(id="dep-" + status, node_id="node-" + status, mode="simulation",
                     model_name="demo-" + status, node_name="显卡-" + status, status=status,
                     recipe_name="演练配方", recipe_id="model-gpt-oss-120b-gguf", tuning_protocol="openai-chat",
                     created_at="2026-01-01T00:00:00Z", ready_at="2026-01-01T00:01:00Z" if status == "running" else "")
                for status in ("starting", "running", "failed")]
        # 重新启动的部署可能保留上一次的就绪时间。
        deps[0].update(ready_at="2026-01-01T00:01:00Z", gateway_access={"protocol": "openai-chat"})
        nodes = [dict(id=d["node_id"], name=d["node_name"], mode="simulation", status="running",
                      source_type="colab", gpu_type="G4", vram_total_gb=96, vram_used_gb=3,
                      gpu_util_percent=0, cu_per_hour=0, keep_alive_count=0, created_at=d["created_at"]) for d in deps]

        def respond(route):
            req = route.request
            path = urlsplit(req.url).path
            if not req.url.startswith(origin + "/"):
                route.abort()
            elif path.startswith(("/api/recipes/", "/api/pool/", "/api/racer/")) and req.method != "GET":
                writes.append((req.method, path))
                route.abort()
            elif path == LIST:
                route.fulfill(json=dict(items=deps, total=3, running_count=2, failed_count=1, stopped_count=0))
            elif path == "/api/pool/nodes":
                route.fulfill(json=dict(items=nodes, total=len(nodes)))
            elif path.endswith("/live-status"):
                if path == PROBE:
                    probes.append(stage)
                    if stage == "断线":
                        route.fulfill(status=503, json={"detail": "演练进度读取暂时中断"})
                        return
                ready = path != PROBE or stage == "ready"
                route.fulfill(json=dict(deployment_id=path.split("/")[-2], mode="simulation", ready=ready,
                                        stage="ready" if ready else stage, process_alive=True,
                                        stage_label="已就绪" if ready else "进程已退出" if stage == "failed" else "正在拉取权重",
                                        latency_ms=17,
                                        recent_logs=[] if ready else ["演练启动阶段", f"weights {percent}% 12 MB/s"]))
            else:
                route.continue_()

        page.route("**/*", respond)
        page.on("pageerror", lambda _: errors.append(True))
        page.clock.install()
        page.goto(origin + "/#/deployments")

        def card(status):
            return page.locator("article").filter(has=page.get_by_title("demo-" + status, exact=True))

        def button(status):
            return card(status).get_by_role("button", name=OPEN, exact=True)

        panel = page.get_by_role("dialog")
        refresh = panel.get_by_role("button", name="刷新进度", exact=True)

        def open_progress():
            button("starting").click()
            steps = panel.locator('[aria-label="模型搭建四阶段进度"]')
            expect(steps).to_be_visible()
            for text in ("下发与装引擎", "架构与核函数", "拉取权重与显存加载", "端口就绪"):
                expect(steps.get_by_text(text, exact=True)).to_be_visible()
            expect(refresh).to_be_enabled()
            expect(panel).to_contain_text("已耗时")
            expect(panel).not_to_contain_text("专属接口密钥")
            expect(panel).not_to_contain_text("专属密钥")
            expect(panel).not_to_contain_text("一键复制三件套")
            expect(panel.get_by_text(re.compile("脱敏启动日志")).first).to_be_visible()
            expect(panel.get_by_text("演练启动阶段", exact=True)).to_be_visible()
            expect(panel.get_by_text(re.compile(fr"^{percent}%\s*·\s*12 MB/s$"))).to_be_visible()
            self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))

        def close_progress():
            panel.get_by_role("button", name="关闭弹窗", exact=True).click()
            expect(panel).to_be_hidden()

        expect(card("running")).to_contain_text("已就绪")
        expect(button("running")).to_have_count(0)
        tabs = page.get_by_role("group", name="部署状态")
        tabs.get_by_role("button", name=re.compile("^失败")).click()
        expect(card("failed")).to_contain_text("部署失败")
        expect(button("failed")).to_have_count(0)
        tabs.get_by_role("button", name=re.compile("^运行中")).click()
        expect(card("starting")).to_contain_text("37%")
        print(f"宽度 {width}，启动中卡片已有 37% 进度，查看入口 {button('starting').count()} 个，"
              f"就绪与失败卡均无入口，部署请求 {len(writes)} 次", flush=True)
        self.assertTrue(button("starting").is_visible(), "未就绪的在线模型缺少“查看部署进度”按钮")
        open_progress()
        self.assertEqual(len(probes), 1, "打开弹窗不应重复探活")
        percent = 54
        with page.expect_response(lambda r: r.url == origin + PROBE and r.ok):
            refresh.click()
        expect(panel.get_by_text(re.compile(r"^54%\s*·\s*12 MB/s$"))).to_be_visible()
        close_progress()
        open_progress()
        close_progress()
        percent = 73
        page.reload()
        expect(card("starting")).to_contain_text("73%")
        open_progress()
        stage = "断线"
        with page.expect_response(lambda r: r.url == origin + PROBE and r.status == 503):
            refresh.click()
        expect(panel.get_by_role("alert")).to_contain_text("演练进度读取暂时中断")
        expect(panel).to_contain_text("73%")
        count = len(probes)
        page.clock.fast_forward(5000)
        self.assertEqual(len(probes), count, "弹窗不应叠加向导的 4.5 秒轮询")
        stage = "ready" if width == 1440 else "failed"
        deps[0]["status"] = "running" if stage == "ready" else "failed"
        page.clock.fast_forward(4000)
        label = "已就绪" if stage == "ready" else "启动异常"
        expect(panel.get_by_text(label, exact=True).first).to_be_visible()
        expect(panel.get_by_role("alert")).to_have_count(0)
        close_progress()
        expect(button("starting")).to_have_count(0)
        self.assertEqual(writes, [], "只查看进度不应触发新部署或节点操作")
        self.assertEqual(errors, [])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
