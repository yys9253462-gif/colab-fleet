"""保持资源条数不变，在演练总览上验证账号、显卡和部署状态的自动刷新。"""
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


class OnboardingResourceRefreshTest(unittest.TestCase):
    def test_eligibility_changes_without_count_changes(self):
        for case in ("存储与混合角色", "冻结算力账号", "显卡巡检状态", "部署运行与停止"):
            for width in (1440, 390):
                with self.subTest(case=case, width=width), simulation(BINARY) as (origin, password, browser, api, headers, data):
                    self.assertEqual(api.get("/api/health").json()["mode"], "simulation")

                    def write(sql, *args):
                        with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as conn, conn:
                            conn.execute(sql, args)

                    def post(path, body):
                        response = api.post(path, headers=headers, data=body)
                        self.assertTrue(response.ok, f"演练管理接口返回 HTTP {response.status}")
                        return response.json()

                    if case in ("存储与混合角色", "冻结算力账号"):
                        index, flag, listing = 1, "has_compute_source", "/api/accounts"
                        account = post(listing, {"alias": "合成引导账号", "email": "refresh@example.invalid",
                                                "role": "storage" if case == "存储与混合角色" else "compute", "tier": "free"})
                        def change(active):
                            body = ({"role": "hybrid" if active else "storage"} if case == "存储与混合角色"
                                    else {"status": "active" if active else "frozen"})
                            response = api.patch(listing + "/" + account["id"], data=body, headers=headers)
                            self.assertTrue(response.ok, f"更新演练账号返回 HTTP {response.status}")
                        if case == "冻结算力账号":
                            change(False)
                    elif case == "显卡巡检状态":
                        index, flag, listing = 2, "has_active_node", "/api/pool/nodes"
                        write("""INSERT INTO pool_nodes(id,name,gpu_type,status,mode,created_at,updated_at,last_heartbeat_at)
                                 VALUES('guide-fixture-node','演练云卡','T4','orphan','simulation',
                                        CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""")
                        def change(active):
                            # 演练停卡接口会删除云卡记录，直接模拟同一张卡两次后台巡检的回执。
                            write("UPDATE pool_nodes SET status=? WHERE id='guide-fixture-node'",
                                  "running" if active else "orphan")
                    else:
                        index, flag, listing = 3, "has_deployment", "/api/recipes/deployments"
                        write("""INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,node_name,status,mode,model_name,created_at)
                                 VALUES('guide-fixture-dep','fixture','演练配方','guide-fixture-node','演练节点',
                                        'loading','simulation','演练模型',CURRENT_TIMESTAMP)""")
                        def change(active):
                            if active:
                                write("UPDATE recipe_deployments SET status='running' WHERE id='guide-fixture-dep'")
                            else:
                                post(listing + "/guide-fixture-dep/stop", {})

                    def verify_source(active):
                        resources = api.get(listing, headers=headers).json()
                        self.assertEqual(len(resources["items"]), 1, "演练期间发生了资源数变化")
                        state = api.get("/api/settings/onboarding", headers=headers).json()
                        self.assertFalse(state.get("completed_steps"), "夹具不应提前手工完成步骤")
                        self.assertEqual(state["detected_steps"][flag], active)

                    verify_source(False)
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.clock.install()
                        errors = []
                        page.on("pageerror", lambda e: errors.append(str(e)))
                        page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)
                        page.goto(origin + "/#/dashboard")
                        checklist = page.get_by_test_id("quickstart-checklist")
                        progress = checklist.get_by_role("progressbar", name="新手上手进度")
                        step = checklist.get_by_role("button", name=re.compile(rf"^{index}\."))
                        expect(progress).to_have_attribute("aria-valuenow", "0")
                        expect(step).to_be_enabled()
                        states = [(progress.get_attribute("aria-valuenow"), step.is_disabled())]
                        for active in (True, False):
                            change(active)
                            verify_source(active)
                            # 观察总览既有的 15/20 秒定时请求，不点击刷新或切页。
                            with page.expect_response(lambda r: r.url == origin + listing and r.ok) as polled:
                                page.clock.fast_forward(31_000)
                            self.assertEqual(len(polled.value.json()["items"]), 1)
                            expected = "25" if active else "0"
                            try:
                                expect(progress).to_have_attribute("aria-valuenow", expected, timeout=1800)
                            except AssertionError:
                                # 两次变化都经过真实刷新周期，再一起核对实际前端状态。
                                pass
                            states.append((progress.get_attribute("aria-valuenow"), step.is_disabled()))
                        self.assertEqual(states, [("0", False), ("25", True), ("0", False)],
                                         "相同资源数下路线图未跟随服务端的 0→1→0")
                        self.assertFalse(errors)
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                    finally:
                        context.close()
                self.assertFalse(Path(data).exists())


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
