"""通过普通界面和临时演练数据库，核对导航与路线图的同一份进度。"""
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


class OnboardingProgressViewsTest(unittest.TestCase):
    def test_completed_checklist_opens_health_check(self):
        with simulation(BINARY) as (origin, pwd, browser, api, headers, _):
            saved = api.patch("/api/settings/onboarding", headers=headers,
                              data={"completed_steps": ["account", "node", "deployment", "inference"]})
            self.assertTrue(saved.ok)
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, pwd)
                    try:
                        page = ctx.new_page()
                        page.goto(origin + "/#/dashboard")
                        expect(page.get_by_test_id("quickstart-checklist")).to_contain_text("全部四步已就绪")
                        if width == 390:
                            page.get_by_role("button", name="打开导航菜单").click()
                            page.get_by_role("button", name="体检 4/4", exact=True).click()
                        else:
                            page.get_by_role("button", name="系统安全体检", exact=True).click()
                        expect(page.get_by_role("dialog", name="系统环形安全与就绪体检中心")).to_be_visible()
                    finally:
                        ctx.close()

    def test_unread_progress_is_not_shown_as_zero(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            saved = api.patch("/api/settings/onboarding", headers=headers, data={"completed_steps": ["inference"]})
            self.assertTrue(saved.ok)
            for width in (1440, 390):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        page = ctx.new_page()
                        held = []
                        page.route("**/api/settings/onboarding", lambda r: held.append(r))
                        with page.expect_request(lambda r: r.url.endswith("/api/settings/onboarding")):
                            page.goto(origin + "/#/accounts")
                        if width == 390:
                            page.get_by_role("button", name="打开导航菜单", exact=True).click()
                            badge = page.get_by_role("dialog", name="主导航菜单").get_by_role("button", name=re.compile(r"^体检"))
                        else:
                            badge = page.locator("header").get_by_role("button", name=re.compile("上手|新手"))
                        expect(badge).to_be_visible()
                        self.assertNotIn("0/4", badge.inner_text())
                        with page.expect_response(lambda r: r.url.endswith("/api/settings/onboarding") and r.ok):
                            held[0].continue_()
                        expect(badge).to_contain_text("1/4")
                    finally:
                        ctx.close()

    def test_header_and_checklist_agree(self):
        for case in ("仅存储账号", "暂停的算力账号", "停止的部署", "有效算力", "手动完成"):
            with self.subTest(case=case), simulation(BINARY) as (origin, password, browser, api, headers, directory):
                expected = 0
                if case in ("仅存储账号", "暂停的算力账号", "有效算力"):
                    role = "storage" if case == "仅存储账号" else "compute"
                    account = api.post("/api/accounts", headers=headers, data={
                        "alias": "开始引导演练", "email": "guide@example.invalid", "role": role, "tier": "free"})
                    self.assertTrue(account.ok)
                    if case == "暂停的算力账号":
                        saved = api.patch("/api/accounts/" + account.json()["id"], headers=headers, data={"status": "paused"})
                        self.assertTrue(saved.ok)
                    expected = int(case == "有效算力")
                elif case == "停止的部署":
                    with closing(sqlite3.connect(Path(directory, "nexus_v2.db"))) as db, db:
                        db.execute("""INSERT INTO recipe_deployments
                            (id,recipe_id,recipe_name,node_id,node_name,status,mode,model_name,created_at)
                            VALUES('fixture-stopped','fixture','本地测试配方','fixture-node','演练节点',
                            'stopped','simulation','演练模型',CURRENT_TIMESTAMP)""")
                else:
                    self.assertTrue(api.patch("/api/settings/onboarding", headers=headers,
                                              data={"completed_steps": ["inference"]}).ok)
                    expected = 1

                current = api.get("/api/settings/onboarding", headers=headers).json()
                keys = (("account","has_compute_source"), ("node","has_active_node"),
                        ("deployment","has_deployment"), ("inference","has_inference"))
                self.assertEqual(sum(bool(current["detected_steps"][key] or step in current["completed_steps"])
                                     for step, key in keys), expected)
                for width in (1440, 390):
                    with self.subTest(width=width):
                        ctx = login(browser, width, origin, password)
                        try:
                            page = ctx.new_page()
                            page.goto(origin + "/#/dashboard")
                            checklist = page.get_by_test_id("quickstart-checklist")
                            expect(checklist).to_contain_text(re.compile(r"已完成\s+" + str(expected) + r"\s*/\s*4"))
                            page.goto(origin + "/#/accounts")
                            if width == 390:
                                page.get_by_role("button", name="打开导航菜单", exact=True).click()
                                drawer = page.get_by_role("dialog", name="主导航菜单")
                                badge = drawer.get_by_role("button", name=re.compile(r"^(体检|上手) "))
                                expect(badge).to_contain_text(str(expected) + "/4", timeout=2500)
                            else:
                                badge = page.get_by_role("button", name=re.compile("上手进度"))
                                expect(badge).to_have_accessible_name("上手进度 " + str(expected) + "/4", timeout=2500)
                        finally:
                            ctx.close()
            self.assertFalse(Path(directory).exists())


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
