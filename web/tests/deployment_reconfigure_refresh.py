"""重配出错后按服务端有效状态恢复探活，所有部署、节点与预检请求均由本地合成。"""

import re
import sys
import unittest
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


LIST = "/api/recipes/deployments"
DEP = LIST + "/dep-demo"
ERROR = "演练原地重载失败，请核对模型状态"

# 旧探针在重配前已经收到完整响应，推迟其解析，覆盖取消请求也来不及阻止的回执。
HOLD = """
() => {
  const read = Response.prototype.text;
  Response.prototype.text = async function() {
    const text = await read.call(this);
    if (this.url.endsWith('/live-status') && !window.releaseOldProbe) {
      await new Promise(resolve => {
        window.releaseOldProbe = resolve;
        document.documentElement.dataset.probeHeld = 'yes';
      });
    }
    return text;
  };
}
"""


class DeploymentReconfigureRefreshTest(unittest.TestCase):
    def test_failed_reconfigure_refreshes_status(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                ctx = login(browser, width, origin, password)
                try:
                    for status in ("starting", "failed"):
                        for late in (False, True):
                            with self.subTest(width=width, status=status, late=late):
                                page = ctx.new_page()
                                try:
                                    self.verify(page, origin, width, status, late)
                                finally:
                                    page.close()
                finally:
                    ctx.close()

    def verify(self, page, origin, width, status, late):
        page.clock.install()
        page.set_default_timeout(5000)
        dep = dict(id="dep-demo", node_id="node-demo", node_name="演练卡", model_name="demo-model",
                   recipe_id="model-qwen4-35b-a3b-gguf", recipe_name="演练配方", mode="simulation",
                   status="running", created_at="2026-01-01T00:00:00Z", ready_at="2026-01-01T00:00:30Z",
                   tuning_protocol="openai-chat", supports_tuning=True, context_param_key="ctx_size",
                   params={"ctx_size": 32768})
        node = dict(id=dep["node_id"], name=dep["node_name"], status="running", mode="simulation",
                    source_type="colab", gpu_type="G4", vram_total_gb=96, vram_used_gb=20,
                    gpu_util_percent=10, cu_per_hour=0, keep_alive_count=0, created_at=dep["created_at"])
        lists, probes, writes, unexpected, errors = [], [], [], [], []
        page.on("pageerror", lambda _: errors.append(True))

        def dispatch(route):
            req = route.request
            path = urlsplit(req.url).path
            if not req.url.startswith(origin + "/"):
                route.abort()
            elif path == LIST and req.method == "GET":
                lists.append(dep["status"])
                failed = dep["status"] == "failed"
                route.fulfill(json=dict(items=[dep], total=1, running_count=int(not failed),
                                        failed_count=int(failed), stopped_count=0))
            elif path == "/api/pool/nodes" and req.method == "GET":
                route.fulfill(json={"items": [node], "total": 1})
            elif path == DEP + "/live-status" and req.method == "GET":
                probes.append(dep["status"])
                ready = dep["status"] == "running"
                stage = "ready" if ready else "failed" if dep["status"] == "failed" else "loading"
                latency = 37 if writes else 17 if len(probes) == 1 else 99
                route.fulfill(json=dict(deployment_id=dep["id"], model_name=dep["model_name"], mode="simulation",
                                        ready=ready, stage=stage, latency_ms=latency, recent_logs=[],
                                        stage_label={"ready": "已就绪", "loading": "演练重新加载", "failed": "部署失败"}[stage]))
            elif path == "/api/recipes/vram-matrix":
                route.fulfill(json=dict(required_vram_gb=23, estimated_disk_gb=25, tiers=[], node_capacities=[
                    dict(node_id=node["id"], total_vram_gb=96, occupied_vram_gb=0, active_deployments=1)]))
            elif path == DEP + "/reconfigure" and req.method == "POST":
                writes.append(req.post_data_json.get("params", {}).get("ctx_size"))
                dep["status"] = status
                route.fulfill(status=500, json={"detail": ERROR})
            elif path.startswith(LIST + "/") or (path.startswith(("/api/recipes/", "/api/pool/")) and req.method != "GET"):
                unexpected.append((req.method, path))
                route.abort()
            else:
                route.continue_()

        page.route("**/*", dispatch)
        page.goto(origin + "/#/deployments")
        card = page.locator("article").filter(has_text=dep["model_name"])
        expect(card.get_by_text("已就绪 · 17ms", exact=True)).to_be_visible()
        if late:
            page.evaluate(HOLD)
            card.get_by_role("button", name="刷新负载", exact=True).click()
            page.locator('html[data-probe-held="yes"]').wait_for(state="attached")
        card.get_by_role("button", name="调优参数", exact=True).click()
        dialog = page.get_by_role("dialog")
        dialog.get_by_role("button", name=re.compile("精度与上下文")).click()
        dialog.get_by_role("button", name=re.compile(r"^16K\b")).click()
        dialog.get_by_role("button", name="保密钥原地重载", exact=True).click()
        expect(dialog).to_contain_text(ERROR)
        self.assertEqual(writes, [16384])
        dialog.get_by_role("button", name="取消", exact=True).click()
        expect(dialog).to_be_hidden()
        if late:
            page.evaluate("""async () => {
                window.releaseOldProbe();
                await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
            }""")
        page.clock.fast_forward(8500)
        page.evaluate("() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))")
        stale = card.get_by_text(re.compile(r"已就绪 · (17|99)ms"))
        print(f"宽度 {width}，重配后 {status}，迟到探针 {late}，列表 {lists}，探针 {probes}，"
              f"旧就绪 {stale.all_text_contents()}", flush=True)
        expect(stale).to_have_count(0, timeout=1000)
        self.assertIn(status, lists, "重配失败后未重新读取部署列表")
        if status == "failed":
            expect(card).to_have_count(0)
            page.get_by_role("button", name=re.compile(r"^失败\s+1$")).click()
            expect(card.get_by_text("部署失败", exact=True)).to_be_visible()
            count = len(probes)
            page.clock.fast_forward(17_000)
            page.evaluate("() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))")
            self.assertEqual(len(probes), count, "已失败的部署仍被轮询")
        else:
            # 缺少 hint 的旧探针使用当前阶段的标准文案，不能复用原模型的就绪状态。
            expect(card.get_by_text("正在加载分片", exact=True)).to_be_visible(timeout=1600)
            self.assertTrue(card.get_by_role("progressbar", name="加载分片", exact=True).is_visible())
            self.assertIn("starting", probes)
            dep["status"] = "running"
            page.clock.fast_forward(8500)
            expect(card.get_by_text("已就绪 · 37ms", exact=True)).to_be_visible(timeout=1800)
        self.assertEqual(unexpected, [])
        self.assertEqual(errors, [])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
