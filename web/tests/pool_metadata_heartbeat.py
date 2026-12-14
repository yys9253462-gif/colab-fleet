"""编辑自有显卡名称和备注，在线模型的最近连通应保持到下一次真实探活。"""
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


class PoolMetadataHeartbeatTest(unittest.TestCase):
    def test_edit_preserves_last_connection(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, api, headers, data):
                stamp = "2026-01-02T09:37:00Z"
                with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                    db.execute("""INSERT INTO pool_nodes (id,name,source_type,gpu_type,status,mode,ssh_host,ssh_user,
                        vram_total_gb,created_at,updated_at,last_heartbeat_at)
                        VALUES ('fixture-host','自有测试卡','ssh','T4','running','simulation',
                                'fixture.example.invalid','fixture',16,?,?,?)""", (stamp, stamp, stamp))
                    db.execute("""INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,node_name,
                        status,mode,model_name,created_at) VALUES ('fixture-dep','model-qwen3-8b','测试配方',
                        'fixture-host','自有测试卡','running','simulation','测试模型',?)""", (stamp,))
                ctx = login(browser, width, origin, password)
                try:
                    models, pool = ctx.new_page(), ctx.new_page()
                    errors = []
                    for page in (models, pool):
                        page.on("pageerror", lambda exc: errors.append(str(exc)))
                    # 固定此页面自己的自动探测，避免把另一次探活混入纯编辑场景。
                    models.route("**/api/recipes/deployments/*/live-status",
                                 lambda route: route.fulfill(json={"ready": True, "stage": "ready", "mode": "simulation"}))
                    models.goto(origin + "/#/deployments")
                    last = models.locator("article span").filter(has_text=re.compile(r"^\s*最近连通\s+\d{2}-"))
                    expect(last).to_be_visible()
                    previous = last.inner_text()
                    pool.goto(origin + "/#/gpu-pool")
                    pool.get_by_role("button", name="编辑主机配置与公钥指纹", exact=True).click()
                    dialog = pool.get_by_role("dialog")
                    dialog.get_by_label("节点展示名称").fill("编辑后的测试卡")
                    dialog.get_by_label("节点备注（可选）", exact=True).fill("仅更新备注")
                    with pool.expect_response(lambda r: r.request.method == "PATCH" and r.url.endswith("/api/pool/nodes/fixture-host")) as saved:
                        dialog.get_by_role("button", name="保存更改").click()
                    self.assertTrue(saved.value.ok)
                    self.assertEqual(saved.value.request.post_data_json, {"name": "编辑后的测试卡", "note": "仅更新备注"})
                    node = saved.value.json()
                    self.assertEqual((node["name"], node["note"]), ("编辑后的测试卡", "仅更新备注"))
                    models.reload()
                    expect(last).to_be_visible()
                    self.assertEqual((node["last_heartbeat_at"], last.inner_text()), (stamp, previous))
                    self.assertEqual(errors, [])
                    for page in (models, pool):
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                finally:
                    ctx.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
