"""验证配方部署的目标显卡，另在隔离演练服务核对一次实际提交后的落库。"""
import json
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


ALPHA, BETA = "fixture-guide-a", "fixture-guide-b"
RECIPE = "model-kokoro-82m"


def seed_nodes(db):
    db.executemany("""INSERT INTO pool_nodes(id,name,gpu_type,status,vram_total_gb,
        disk_total_gb,mode,created_at,updated_at,last_heartbeat_at)
        VALUES(?,?,?,'running',?,195,'simulation', CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)""",
        [(ALPHA, "甲演练卡", "G4-96GB", 96), (BETA, "乙演练卡", "L4", 24)])


def enter_from_beta(page, origin):
    page.goto(origin + "/#/gpu-pool")
    card = page.locator(".nexus-card-hover").filter(has=page.get_by_text("乙演练卡", exact=True))
    card.get_by_role("button", name="搭模型", exact=True).click()
    page.wait_for_url("**/#/recipes")
    expect(page.get_by_label("选择参考在线显卡")).to_have_value(BETA)


def open_kokoro(page):
    page.get_by_placeholder(re.compile("^搜模型名")).fill("Kokoro-82M")
    headings = page.locator("h3[title]")
    expect(headings).to_have_count(1)
    expect(headings).to_contain_text(re.compile("Kokoro", re.I))
    page.get_by_role("button", name="一键部署", exact=True).click()
    expect(page.get_by_role("dialog")).to_be_visible()


def refresh_nodes(page, origin):
    # 与用户离开再回到窗口相同，通过正常的过期查询刷新，不操作应用内部状态。
    page.clock.install()
    page.clock.fast_forward(65_000)
    with page.expect_response(lambda r: r.url == origin + "/api/pool/nodes" and r.ok):
        page.evaluate("window.dispatchEvent(new Event('visibilitychange'))")
    page.evaluate("() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))")


class RecipeDeployTargetTest(unittest.TestCase):
    def test_explicit_target_survives_recommendation_and_refresh(self):
        for width in (1440, 390):
            for case in ("从乙搭模型", "手选参考显卡乙", "乙可混部", "默认推荐", "自动参考卡已占满",
                         "指定乙显存不足", "向导手动选甲", "乙掉线后重选"):
                with self.subTest(width=width, case=case), simulation(BINARY) as (origin, password, browser, _, _, data):
                    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                        seed_nodes(db)
                        if case in ("自动参考卡已占满", "乙可混部"):
                            busy_node = ALPHA if case == "自动参考卡已占满" else BETA
                            busy_name = "甲演练卡" if busy_node == ALPHA else "乙演练卡"
                            db.execute("""INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,node_name,status,
                                mode,model_name,created_at) VALUES('fixture-existing',?,'已有小模型',?,?,
                                'running','simulation','演练已有模型',CURRENT_TIMESTAMP)""", (RECIPE, busy_node, busy_name))
                            if busy_node == ALPHA:
                                db.execute("UPDATE pool_nodes SET vram_used_gb=vram_total_gb-0.1, vram_used_observed=1 WHERE id=?", (ALPHA,))
                    context = login(browser, width, origin, password)
                    try:
                        self.check(context.new_page(), origin, data, case)
                    finally:
                        context.close()
                    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db:
                        self.assertEqual(db.execute("SELECT COUNT(*) FROM recipe_deployments").fetchone()[0],
                                         int(case in ("自动参考卡已占满", "乙可混部")), "浏览器提交不应真正创建部署")
                self.assertFalse(Path(data).exists())

    def check(self, page, origin, data, case):
        page.set_default_timeout(5000)
        submissions, errors = [], []
        deploy = origin + "/api/recipes/deploy"
        page.on("pageerror", lambda error: errors.append(str(error)))

        def record(route):
            submissions.append(route.request.post_data_json)
            route.fulfill(status=409, json={"detail": "演练已记录目标，未下发部署"})

        page.route(deploy, record)
        if case in ("默认推荐", "自动参考卡已占满", "手选参考显卡乙"):
            page.goto(origin + "/#/recipes")
            if case == "手选参考显卡乙":
                guide = page.get_by_label("选择参考在线显卡")
                guide.select_option(BETA)
                expect(guide).to_have_value(BETA)
        else:
            enter_from_beta(page, origin)
        open_kokoro(page)
        dialog = page.get_by_role("dialog")
        target = dialog.get_by_label(re.compile("目标算力节点|目标显卡"))
        button = dialog.get_by_role("button", name=re.compile("确认一键部署|同卡混部.*部署"))
        target.wait_for()
        self.assertEqual(set(target.locator("option").evaluate_all("options => options.map(o => o.value)")), {ALPHA, BETA})
        if case == "乙可混部":
            expect(dialog.get_by_role("button", name=re.compile("同卡混部.*部署"))).to_be_enabled()
        expected = ALPHA if case == "默认推荐" else BETA
        if case == "指定乙显存不足":
            # 广场会在显存明显不足时隐藏部署按钮；先打开目标向导，再通过正常刷新更新卡容量。
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                db.execute("UPDATE pool_nodes SET vram_total_gb=0.25 WHERE id=?", (BETA,))
            refresh_nodes(page, origin)
            self.assertEqual(target.input_value(), BETA, "指定卡显存不足时被自动换成了另一张卡")
            expect(dialog.get_by_role("button", name=re.compile("显存超红线"))).to_be_disabled()
            target.select_option(ALPHA)
            expected = ALPHA
        expect(button).to_be_enabled()
        if case in ("向导手动选甲", "乙掉线后重选"):
            # 独立验证已明确点击的选择，不让旧版首次打开就选错卡掩盖刷新时的行为。
            target.select_option(BETA)
            if case == "向导手动选甲":
                target.select_option(ALPHA)
                expected = ALPHA
            with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                if case == "乙掉线后重选":
                    db.execute("UPDATE pool_nodes SET status='orphan' WHERE id=?", (BETA,))
                else:
                    db.execute("UPDATE pool_nodes SET vram_total_gb=16 WHERE id=?", (ALPHA,))
            refresh_nodes(page, origin)
            if case == "乙掉线后重选":
                self.assertFalse(target.input_value() == ALPHA or (button.is_visible() and button.is_enabled()),
                                 "原显卡离线后，向导改到了其他显卡并允许直接提交")
                expect(dialog.get_by_role("button", name="请重新选择目标显卡")).to_be_disabled()
                self.assertFalse(submissions)
                target.select_option(ALPHA)
                expected = ALPHA
        shown = target.input_value()
        with page.expect_response(lambda r: r.url == deploy and r.status == 409):
            button.click()
        self.assertEqual(len(submissions), 1)
        payload = submissions[0]
        self.assertEqual((shown, payload["node_id"]), (expected, expected), "向导所选显卡与用户指定目标不一致")
        self.assertEqual(payload["recipe_id"], RECIPE)
        self.assertFalse(payload.get("replace_existing"), "未选择替换时不可停掉已有模型")
        self.assertFalse(errors)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))

    def test_simulation_persists_only_the_selected_node(self):
        for width, port in ((1440, 18091), (390, 18092)):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, api, headers, data):
                self.assertEqual(urlsplit(origin).hostname, "127.0.0.1")
                self.assertEqual(api.get("/api/health").json().get("mode"), "simulation")
                self.assertEqual(api.get("/api/settings", headers=headers).json().get("mode"), "simulation")
                file = Path(data, "nexus_v2.db")
                with closing(sqlite3.connect(file)) as db, db:
                    self.assertEqual(db.execute("SELECT COUNT(*) FROM accounts").fetchone()[0], 0)
                    self.assertEqual(db.execute("SELECT COUNT(*) FROM recipe_deployments").fetchone()[0], 0)
                    seed_nodes(db)
                context = login(browser, width, origin, password)
                try:
                    page = context.new_page()
                    enter_from_beta(page, origin)
                    open_kokoro(page)
                    dialog = page.get_by_role("dialog")
                    dialog.get_by_role("button", name=re.compile("^高级运行参数")).click()
                    dialog.get_by_label("语音服务端口", exact=True).fill(str(port))
                    deploy = origin + "/api/recipes/deploy"
                    with page.expect_response(lambda r: r.url == deploy and r.request.method == "POST") as posted:
                        dialog.get_by_role("button", name="确认一键部署", exact=True).click()
                    self.assertTrue(posted.value.ok, f"本地部署接口返回 HTTP {posted.value.status}")
                    body = posted.value.request.post_data_json
                    with closing(sqlite3.connect(file)) as db:
                        rows = db.execute("SELECT node_id,recipe_id,mode,status,params_json FROM recipe_deployments").fetchall()
                    self.assertEqual(len(rows), 1)
                    node, recipe, mode, status, raw_params = rows[0]
                    self.assertEqual((node, recipe, mode, status), (BETA, RECIPE, "simulation", "running"),
                                     "本地服务落库的承载节点与显卡池指定目标不一致")
                    self.assertEqual((body["node_id"], body["recipe_id"], body["replace_existing"]), (BETA, RECIPE, False))
                    params = json.loads(raw_params)
                    self.assertEqual(params, body["params"])
                    self.assertEqual((params["model_id"], params["port"]), ("hexgrad/Kokoro-82M", port))
                finally:
                    context.close()
            self.assertFalse(Path(data).exists())


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
