"""临时演练库中通过网页恢复自定义配方，核对同页导航和 HTTP 条件缓存。"""
import json
import re
import sys
import unittest
from pathlib import Path

from playwright.sync_api import Error, TimeoutError as PlaywrightTimeout

from browser_simulation import login, simulation


CATALOG = "/api/recipes"
BACKUP = "/api/system/backup"
CUSTOM_ID = "custom-restore-fixture"
FIRST, SECOND = "演练配方甲", "演练配方乙"


def upload(page, snapshot, expected_status):
    page.evaluate("location.hash = '/settings?tab=backup'")
    panel = page.locator("section").filter(has=page.get_by_role("heading", name="导入备份并原子恢复"))
    panel.locator('input[type="file"]').set_input_files({
        "name": "配方演练.json", "mimeType": "application/json",
        "buffer": json.dumps(snapshot, ensure_ascii=False).encode("utf-8"),
    })
    panel.get_by_role("button", name="确认并原子恢复上方配置快照").click()
    dialog = page.get_by_role("dialog", name="确认原子恢复脱敏配置快照")
    count = len(snapshot["custom_recipes"])
    dialog.get_by_text(re.compile(rf"自定义模型配方.*{count} 款")).wait_for()
    dialog.get_by_role("checkbox").check()
    with page.expect_response(lambda r: r.url.endswith(BACKUP) and r.request.method == "POST") as sent:
        dialog.get_by_role("button", name="确认执行原子恢复").click()
    if sent.value.status != expected_status:
        raise AssertionError(f"恢复请求返回 HTTP {sent.value.status}，期望 {expected_status}")
    if expected_status == 200:
        if sent.value.json()["restored_recipes_count"] != count:
            raise AssertionError("恢复回执中的配方数量不符")
        dialog.wait_for(state="hidden")
        panel.get_by_role("button", name="前往模型广场查看").click()
    else:
        page.get_by_test_id("nexus-toast-stack").get_by_text("恢复配置快照失败", exact=True).wait_for()
        dialog.get_by_role("button", name="取消", exact=True).click()
        page.evaluate("location.hash = '/recipes'")


def custom_names(response):
    return [item["name"] for item in response.json()["items"] if item["id"] == CUSTOM_ID]


class BackupRecipeRefresh(unittest.TestCase):
    def test_restored_catalog(self):
        for width in (1440, 390):
            with simulation(BINARY) as (origin, password, browser, api, headers, data):
                def get(path, etag=None):
                    extra = {"If-None-Match": etag} if etag else {}
                    try:
                        return api.get(path, headers={**headers, **extra})
                    except Error:
                        raise AssertionError(f"本机 GET {path} 失败") from None

                base = get(BACKUP).json()
                for case, before, after in (("新增", None, FIRST), ("覆盖", FIRST, SECOND),
                                            ("无配方", SECOND, SECOND), ("拒绝无效配方", SECOND, SECOND)):
                    with self.subTest(width=width, case=case):
                        ctx = login(browser, width, origin, password)
                        try:
                            self.check(ctx.new_page(), origin, get, base, case, before, after)
                        finally:
                            ctx.close()
            self.assertFalse(Path(data).exists())

    def check(self, page, origin, get, base, case, before, after):
        page.set_default_timeout(5000)
        initial = get(CATALOG)
        old = initial.headers.get("etag")
        self.assertTrue(old)
        self.assertEqual(custom_names(initial), [before] if before else [])
        self.assertEqual(get(CATALOG, old).status, 304)

        # 预热当前标签的查询和浏览器缓存，切换路由时不刷新页面。
        errors = []
        page.on("pageerror", lambda err: errors.append(type(err).__name__))
        page.goto(origin + "/#/recipes")
        page.locator("article h3[title]").first.wait_for()
        if before:
            page.get_by_placeholder(re.compile("搜模型名")).fill(before)
            page.get_by_title(before, exact=True).first.wait_for()

        rejected = case == "拒绝无效配方"
        recipe = dict(id=CUSTOM_ID, name="不应写入" if rejected else after, category="llm",
                      estimated_vram_gb=8, estimated_disk_gb=12, model_repo="example/fixture",
                      workflow_json={"engine": "vllm", "port": 8111})
        rows = [] if case == "无配方" else [recipe]
        if rejected:
            rows.append(dict(recipe, id="model-reserved", name="内置保留编号"))
        upload(page, dict(base, custom_recipes=rows), 400 if rejected else 200)

        conditional = get(CATALOG, old)
        latest = get(CATALOG)
        new = latest.headers.get("etag")
        self.assertTrue(new)
        self.assertEqual(custom_names(latest), [after])
        self.assertEqual(get(CATALOG, new).status, 304)
        page.get_by_placeholder(re.compile("搜模型名")).fill(after)
        try:
            page.get_by_title(after, exact=True).first.wait_for(timeout=2200)
            visible = True
        except PlaywrightTimeout:
            visible = False
        changed = before != after
        self.assertEqual((conditional.status, new != old, visible),
                         (200 if changed else 304, changed, True),
                         f"旧标签条件请求 HTTP {conditional.status}，ETag {old} → {new}，新配方可见={visible}")
        if changed:
            self.assertEqual(conditional.headers.get("etag"), new)
            self.assertEqual(custom_names(conditional), [after])
        else:
            self.assertEqual(conditional.body(), b"")
            self.assertEqual(initial.json()["items"], latest.json()["items"])
        self.assertFalse(errors)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
