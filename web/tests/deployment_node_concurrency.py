"""在线模型页同卡多模型与跨卡并发。节点、部署、探活和写请求全由浏览器模拟。"""
import re
import sys
import unittest
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


A, B = "node-a", "node-b"
MODELS = (("甲主模型", A), ("甲同卡模型", A), ("乙主模型", B))
CONTROLS = re.compile(r"/api/pool/nodes/(node-a|node-b)/(heartbeat|keep-alive)")


class DeploymentNodeConcurrency(unittest.TestCase):
    def test_pending_actions_follow_node(self):
        with simulation(BINARY) as (origin, password, browser, _, _, data):
            for width in (1440, 390):
                ctx = login(browser, width, origin, password)
                try:
                    for action in ("立即心跳", "开关保活", "修改间隔"):
                        with self.subTest(width=width, action=action):
                            page = ctx.new_page()
                            try:
                                self.check(page, origin, action)
                            finally:
                                page.close()
                finally:
                    ctx.close()
        self.assertFalse(Path(data).exists())

    def check(self, page, origin, action):
        page.set_default_timeout(5000)
        heart = action == "立即心跳"
        toggle = action == "开关保活"
        operation = "heartbeat" if heart else "keep-alive"
        nodes = {key: dict(id=key, name=name, status="running", mode="simulation", source_type="colab",
                           gpu_type="T4", vram_total_gb=16, vram_used_gb=2, keep_alive_count=1,
                           keep_alive_enabled=not (toggle and key == B), keep_alive_interval_seconds=300)
                 for key, name in ((A, "演练甲卡"), (B, "演练乙卡"))}
        models = [dict(id=f"dep-{i}", model_name=name, node_id=key, node_name=nodes[key]["name"],
                       status="running", mode="simulation", recipe_name="演练配方", elapsed_seconds=60,
                       created_at="2026-01-01T00:00:00Z", ready_at="2026-01-01T00:01:00Z")
                  for i, (name, key) in enumerate(MODELS)]
        calls, pending, blocked, errors = [], {}, [], []
        page.on("pageerror", lambda exc: errors.append(type(exc).__name__))

        def intercept(route):
            req = route.request
            path = urlsplit(req.url).path
            match = CONTROLS.fullmatch(path)
            if not req.url.startswith(origin + "/"):
                blocked.append("外部请求")
                route.abort()
            elif match and req.method == "POST":
                key, kind = match.groups()
                body = req.post_data_json if kind == "keep-alive" else None
                calls.append((key, kind, body))
                if key in pending:
                    route.fulfill(status=409, json={"detail": "模拟收到同卡重复请求"})
                else:
                    pending[key] = (route, body)
            elif req.method != "GET" or match:
                blocked.append("未预期操作")
                route.abort()
            elif path == "/api/pool/nodes":
                route.fulfill(json={"items": list(nodes.values()), "total": 2, "stats": {"mode": "simulation"}})
            elif path == "/api/recipes/deployments":
                route.fulfill(json={"items": models, "total": len(models)})
            elif path.startswith("/api/recipes/deployments/") and path.endswith("/live-status"):
                route.fulfill(json=dict(stage="ready", stage_label="已就绪", ready=True,
                                        mode="simulation", recent_logs=[]))
            elif path == "/api/accounts":
                route.fulfill(json={"items": [], "total": 0, "mode": "simulation"})
            else:
                route.continue_()

        page.route("**/*", intercept)
        page.goto(origin + "/#/deployments")
        cards = [page.locator("article").filter(has=page.get_by_role("heading", name=name, exact=True))
                 for name, _ in MODELS]
        heartbeat = [card.get_by_title(re.compile("立即向承载显卡发送一次保活心跳")) for card in cards]
        switch = [card.get_by_title(re.compile("^(开启|关闭)承载显卡周期自动保活")) for card in cards]
        controls = heartbeat if heart else switch
        presets = [card.get_by_role("button", name=re.compile(r"^(3|5|10) 分$")) for card in cards]
        stack = page.get_by_test_id("nexus-toast-stack")
        for button in controls:
            expect(button).to_be_enabled()

        def submit(i):
            key = MODELS[i][1]
            target = f"{origin}/api/pool/nodes/{key}/{operation}"
            button = controls[i] if heart or toggle else cards[i].get_by_role(
                "button", name="10 分" if key == A else "3 分", exact=True)
            with page.expect_request(lambda req: req.url == target and req.method == "POST"):
                button.click()
            expect(controls[i]).to_be_disabled()
            self.assertIn(key, pending)

        def answer(key, success):
            route, body = pending.pop(key)
            note = nodes[key]["name"] + ("模拟成功" if success else "模拟失败")
            if success:
                if body:
                    nodes[key].update(keep_alive_enabled=body["enabled"],
                                      keep_alive_interval_seconds=body["interval_seconds"])
                route.fulfill(json={"ok": True, "alive": True, "message": note})
            else:
                route.fulfill(status=400, json={"detail": note})
            expect(stack).to_contain_text(note)
            expect(controls[0 if key == A else 2]).to_be_enabled()

        def locked(i):
            if not heart and nodes[MODELS[i][1]]["keep_alive_enabled"]:
                if presets[i].count() != 3 or not presets[i].evaluate_all("els => els.every(el => el.disabled)"):
                    return False
            return controls[i].is_disabled()

        submit(0)
        self.assertTrue(locked(0) and locked(1), "甲卡的两个模型需共用在途状态")
        expect(controls[2]).to_be_enabled()
        submit(2)
        both_locked = all(locked(i) for i in range(3))
        # 从甲的第二张模型卡尝试重复心跳，或在开关与间隔之间交叉点击。
        duplicate = cards[1].get_by_role("button", name="10 分", exact=True) if toggle else controls[1]
        duplicate.evaluate("button => button.click()")
        answer(A, False)
        expect(controls[1]).to_be_enabled()
        peer_locked = locked(2)
        submit(1)
        answer(B, True)
        retry_locked = locked(0) and locked(1)
        answer(A, True)
        for button in controls:
            expect(button).to_be_enabled()
        if not heart:
            for i, card in enumerate(cards):
                hint = ("自动保活未开启" if i < 2 else "自动保活 · 每 5 分") if toggle else (
                    "自动保活 · 每 10 分" if i < 2 else "自动保活 · 每 3 分")
                expect(card).to_contain_text(hint)
        self.assertFalse(blocked or errors or pending)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))

        def expected(key):
            body = None if heart else dict(enabled=not toggle or key == B,
                                           interval_seconds=300 if toggle else (600 if key == A else 180))
            return key, operation, body

        self.assertEqual(calls, [expected(A), expected(B), expected(A)],
                         f"同卡重复派发。两卡在途锁定={both_locked}，甲失败后乙锁定={peer_locked}，乙完成后甲重试锁定={retry_locked}")
        self.assertTrue(both_locked and peer_locked and retry_locked, "回执只能解锁其所属节点")


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
