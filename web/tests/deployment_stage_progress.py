"""回放混合的下载、加载、编译日志，校验三处部署进度和真实百分比。"""

import re
import sys
import unittest
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


LIST = "/api/recipes/deployments"
PROBE = LIST + "/dep-stage/live-status"
OPEN = "查看部署进度"
TITLES = {"downloading": "下载权重", "loading": "加载分片", "compiling": "编译引擎", "ready": "已就绪"}
GIB = 1024**3


class DeploymentStageProgressTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        service = simulation(BINARY)
        cls.origin, cls.password, cls.browser, api, headers, _ = service.__enter__()
        cls.addClassCleanup(service.__exit__, None, None, None)
        account = api.post("/api/accounts", headers=headers, data={
            "alias": "分阶段进度演练", "email": "stage@example.invalid", "cu_balance": 100})
        assert account.ok, account.status
        task = api.post("/api/racer/start", headers=headers, data={
            "account_ids": [account.json()["id"]], "gpu_priority": ["G4-96GB"],
            "max_attempts": 1, "execute_sync": True})
        assert task.ok, task.status
        cls.node_id = task.json()["winner_node_id"]

    def test_stage_progress(self):
        for width in (1440, 390):
            for wizard in (True, False):
                with self.subTest(width=width, entry="部署向导" if wizard else "在线模型"):
                    context = login(self.browser, width, self.origin, self.password)
                    try:
                        self.replay(context.new_page(), wizard, width)
                    finally:
                        context.close()

    def replay(self, page, wizard, width):
        deploy = dict(id="dep-stage", node_id=self.node_id, node_name="演练节点", mode="simulation",
                      recipe_name="分阶段进度演练", recipe_id="model-gpt-oss-120b-gguf",
                      model_name="example/test", status="starting", created_at="2026-01-01T00:00:00Z",
                      gateway_access={"base_url": self.origin + "/v1", "protocol": "openai-chat"})
        probe, writes, errors = {}, [], []
        # 旧下载行会在真实探针中保留到后续阶段。不能从它提取当前百分比或速度。
        old_logs = ["Downloading weights.safetensors 97% 88 MB/s", "Downloading dependency.whl 99% 12 MB/s"]

        def set_phase(phase, **progress):
            probe.update(deployment_id=deploy["id"], node_id=self.node_id, model_name=deploy["model_name"],
                         stage=phase, stage_label=TITLES[phase], recent_logs=old_logs, mode="simulation",
                         ready=phase == "ready", process_alive=True, latency_ms=19)
            if phase != "ready":
                probe["startup_progress"] = dict(phase=phase, **progress)

        def respond(route):
            req = route.request
            path = urlsplit(req.url).path
            if not req.url.startswith(self.origin + "/"):
                route.abort()
            elif path == "/api/recipes/vram-matrix":
                route.fulfill(json={"input": req.post_data_json, "required_vram_gb": 60,
                    "estimate_basis": "architecture", "estimated_disk_gb": 64, "disk_limit_gb": 195,
                    "breakdown": {"weights_gb": 56, "kv_cache_gb": 2, "runtime_overhead_gb": 2},
                    "tiers": [], "node_capacities": [{"node_id": self.node_id, "total_vram_gb": 96,
                        "occupied_vram_gb": 0, "replace_occupied_vram_gb": 0, "active_deployments": 0}]})
            elif path == "/api/recipes/deploy":
                writes.append(path)
                route.fulfill(status=201, json=deploy)
            elif path == PROBE:
                route.fulfill(json=probe)
            elif path == LIST and req.method == "GET":
                route.fulfill(json=dict(items=[deploy], total=1, running_count=1))
            elif path.startswith(("/api/recipes/", "/api/pool/", "/api/racer/")) and req.method != "GET":
                writes.append(path)
                route.abort()
            else:
                route.continue_()

        page.route("**/*", respond)
        page.clock.install()
        page.emulate_media(reduced_motion="reduce")
        page.on("pageerror", lambda _: errors.append("脚本异常"))
        page.on("console", lambda msg: errors.append("控制台报错") if msg.type == "error" else None)
        page.set_default_timeout(6000)
        panel = page.get_by_role("dialog")
        card = page.locator("article").filter(has=page.get_by_title(deploy["model_name"], exact=True))
        open_btn = card.get_by_role("button", name=OPEN, exact=True)

        def check(container, percent, counter=""):
            box = container.get_by_test_id("startup-progress")
            title = TITLES[probe["stage"]]
            expect(container).to_contain_text(title)
            stale = container.get_by_text(re.compile(r"^97%\s*·\s*88 MB/s$"))
            self.assertEqual(stale.count(), 0, f"{title}误用了旧日志中的 97% 和 88 MB/s")
            expect(box).to_contain_text(title, timeout=1800)
            bar = box.get_by_role("progressbar", name=title, exact=True)
            expect(bar).to_be_visible()
            if percent is None:
                expect(box).to_contain_text("未上报百分比")
                self.assertIsNone(bar.get_attribute("aria-valuenow"))
                self.assertNotIn("%", box.inner_text())
            else:
                expect(bar).to_have_attribute("aria-valuenow", str(percent))
                expect(box).to_contain_text(f"{percent}%")
            # 文字、无障碍值和进度条宽度必须一致，未上报或真实 0% 时不保底填充。
            filled = bar.evaluate("""async el => {
                await Promise.all(el.getAnimations({subtree:true})
                    .filter(a => a.transitionProperty === "width").map(a => a.finished));
                return (el.firstElementChild?.getBoundingClientRect().width || 0) * 100 / el.getBoundingClientRect().width;
            }
            """)
            self.assertAlmostEqual(filled, percent or 0, delta=0.1)
            if counter:
                expect(box).to_contain_text(counter)
            self.assertNotRegex(box.inner_text(), r"97%|99%|88 MB/s|12 MB/s")
            self.assertTrue(box.evaluate("el => el.scrollWidth <= el.clientWidth + 1"))
            self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))

        def refresh(phase, **progress):
            set_phase(phase, **progress)
            with page.expect_response(lambda r: r.url == self.origin + PROBE and r.ok):
                panel.get_by_role("button", name="刷新进度", exact=True).click()

        if wizard:
            set_phase("downloading", unit="bytes", percent=0, completed=0, total=8 * GIB)
            page.goto(self.origin + "/#/recipes?search=gpt-oss-120b")
            page.get_by_role("button", name="一键部署", exact=True).click()
            panel.get_by_role("button", name="确认一键部署", exact=True).click()
            check(panel, 0)
            refresh("downloading", unit="bytes", percent=25, completed=2 * GIB, total=8 * GIB, speed_text="21 MiB/s")
            check(panel, 25, "21 MiB/s")
            expect(panel.get_by_test_id("startup-progress")).to_contain_text("2/8 GiB")
            set_phase("loading", unit="shards", percent=18.2, completed=6, total=33)
            # 不点刷新，等待向导的下一次自动探针切换为加载分片。
            with page.expect_response(lambda r: r.url == self.origin + PROBE and r.ok):
                page.clock.fast_forward(5000)
        else:
            set_phase("loading", unit="shards", percent=18.2, completed=6, total=33)
            page.goto(self.origin + "/#/deployments")
            check(card, 18.2, "6/33")
            open_btn.click()
        check(panel, 18.2, "6/33")
        refresh("compiling")
        check(panel, None)
        refresh("compiling", unit="steps", percent=82, completed=41, total=50)
        check(panel, 82, "41/50")
        if not wizard:
            panel.get_by_role("button", name="关闭弹窗", exact=True).click()
            expect(panel).to_be_hidden()
            check(card, 82, "41/50")
            page.reload()
            check(card, 82, "41/50")
            open_btn.click()
            check(panel, 82, "41/50")
        # 即使收到了缓存中的上一阶段数据，就绪态也不应保留进度条。
        refresh("ready")
        expect(panel.get_by_text("已就绪", exact=True).first).to_be_visible()
        expect(panel.get_by_test_id("startup-progress")).to_have_count(0)
        if not wizard:
            expect(card.get_by_test_id("startup-progress")).to_have_count(0)
            expect(open_btn).to_have_count(0)
        self.assertEqual(writes, ["/api/recipes/deploy"] if wizard else [])
        self.assertEqual(errors, [])
        print(width, "部署向导 0% → 25% →" if wizard else "在线模型及重开", "6/33 → 无比例 → 82% → 就绪", flush=True)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
