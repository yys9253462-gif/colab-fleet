"""在线模型的失败记录与实时探针只用合成数据，验证刷新后仍能定位 KV 缓存不足。"""

import re
import sys
import unittest
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


LIST = "/api/recipes/deployments"
TITLE = "上下文过长，KV 缓存不足"
SAVED = "[部署诊断] KV 缓存不足。请求 1048576 个词元，需 23.97 GiB，可用 20.91 GiB，预计上限 887808 个词元。"
RAW = ("ValueError: To serve at least one request with the model's max seq len (1048576), "
       "(23.97 GiB KV cache is needed, which is larger than the available KV cache memory (20.91 GiB). "
       "Based on the available memory, the estimated maximum model length is 887808.")


class DeploymentFailureEvidenceTest(unittest.TestCase):
    def test_kv_cache_diagnosis(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                ctx = login(browser, width, origin, password)
                try:
                    for live in (False, True):
                        with self.subTest(width=width, source="实时探针" if live else "已保存记录"):
                            page = ctx.new_page()
                            try:
                                self.check(page, origin, width, live)
                            finally:
                                page.close()
                finally:
                    ctx.close()

    def check(self, page, origin, width, live):
        writes, probes, errors = [], [], []
        logs = ["远端启动脚本下发成功，后台正拉取权重并加载显存"]
        dep = dict(id="dep-evidence", node_id="node-demo", node_name="演练显卡", mode="simulation",
                   model_name="demo/kv-test", recipe_name="上下文演练", tuning_protocol="openai-chat",
                   recipe_id="model-qwen4-35b-a3b-uncensored",
                   created_at="2026-01-01T00:00:00Z", status="starting" if live else "failed",
                   logs=logs if live else [*logs, SAVED])

        def respond(route):
            req = route.request
            path = urlsplit(req.url).path
            if not req.url.startswith(origin + "/"):
                route.abort()
            elif path == "/api/pool/nodes" and req.method == "GET":
                route.fulfill(json={"items": [dict(id=dep["node_id"], name=dep["node_name"], status="running",
                              source_type="colab", gpu_type="G4", vram_total_gb=96, vram_used_gb=0,
                              mode="simulation", created_at=dep["created_at"])]})
            elif path == "/api/recipes/vram-matrix" and req.method == "POST":
                # 仅允许在隔离后端计算显存预估，不向任何节点提交部署。
                route.continue_()
            elif req.method != "GET" and path.startswith(("/api/recipes/", "/api/pool/", "/api/racer/")):
                writes.append((req.method, path))
                route.abort()
            elif path == LIST:
                route.fulfill(json=dict(items=[dep], total=1, running_count=int(live), failed_count=int(not live)))
            elif path.endswith("/live-status"):
                probes.append(path)
                route.fulfill(json=dict(deployment_id=dep["id"], node_id=dep["node_id"], mode="simulation",
                                        ready=False, stage="failed", stage_label="进程已退出", process_alive=False,
                                        recent_logs=[RAW], elapsed_seconds=23))
            else:
                route.continue_()

        page.route("**/*", respond)
        page.on("pageerror", lambda _: errors.append(True))
        card = page.locator("article").filter(has_text=dep["model_name"])
        page.goto(origin + "/#/deployments")
        for attempt in range(1 if live else 2):
            if attempt:
                page.reload()
            if live:
                expect(card).to_contain_text("进程已退出")
            else:
                page.get_by_role("group", name="部署状态").get_by_role("button", name=re.compile("^失败")).click()
                expect(card).to_contain_text("部署失败")
            evidence = card.inner_text()
            print(f"宽度 {width}，{'实时探针' if live else '已保存记录'}，刷新 {attempt} 次，"
                  f"中文诊断 {TITLE in evidence}，写请求 {len(writes)} 次", flush=True)
            with self.subTest(reload=attempt):
                expect(card.get_by_text(TITLE, exact=False).first).to_be_visible(timeout=800)
                # 证据要在诊断正文直接可读，不能只出现在折叠或截断的日志里。
                details = " ".join(card.locator("p, li").all_inner_texts()).replace(",", "")
                for number in ("23.97", "20.91", "887808"):
                    self.assertIn(number, details)
                self.assertRegex(details, r"(?:调低|降低|缩短|调小|下调|调降|减小|减少|降到|降至|改为|改成|更短).{0,20}上下文|"
                                          r"上下文.{0,20}(?:调低|降低|缩短|调小|下调|调降|减小|减少|降到|降至|改为|改成|更短)")
                self.assertIn("800K", details)
                if not live:
                    card.get_by_role("button", name="展开日志", exact=True).click()
                    expect(card.get_by_text("已保存的部署日志", exact=False)).to_be_visible()
            if not live and attempt:
                card.get_by_role("button", name="调整上下文", exact=True).click()
                wizard = page.get_by_role("dialog")
                expect(wizard.get_by_text("最大上下文长度", exact=True)).to_be_visible()
                wizard.get_by_role("button", name="800K", exact=True).click()
                wizard.get_by_role("button", name="关闭弹窗", exact=True).click()
                expect(wizard).to_be_hidden()
            self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
            self.assertEqual(writes, [])
            self.assertEqual(errors, [])
        self.assertEqual(bool(probes), live, "已保存的诊断应当无需重新连接节点")


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
