"""本机演练检查 100 字的配方导入、重命名和克隆。"""

import re
import sys
import unittest

from playwright.sync_api import expect
from browser_simulation import login, simulation


class RecipeNameLimit(unittest.TestCase):
    def test_long_names(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            for width in (1440, 390):
                ctx = login(browser, width, origin, password)
                try:
                    label = "r" + str(width)
                    source = label.ljust(100, "a")
                    created = api.post("/api/recipes/import", headers=headers, data={
                        "name": source, "category": "custom", "workflow_json": {"port": 8370}
                    })
                    self.assertTrue(created.ok, created.status)
                    for case in ("默认副本", "手填过长", "100字中文", "改名", "导入超限"):
                        with self.subTest(width=width, case=case):
                            page = ctx.new_page()
                            try:
                                self.check(page, origin, case, label, source)
                            finally:
                                page.close()
                finally:
                    ctx.close()

    def check(self, page, origin, case, label, source):
        page.set_default_timeout(6500)
        writes, errors = [], []
        page.on("pageerror", lambda e: errors.append(type(e).__name__))
        page.on("request", lambda r: writes.append(r.method) if r.method in ("POST", "PATCH")
                and r.url.startswith(origin + "/api/recipes") else None)
        page.goto(origin + "/#/recipes")
        page.get_by_placeholder(re.compile("搜模型名")).fill(label)
        card = page.locator("article").filter(has=page.get_by_title(source, exact=True))
        dialog = page.get_by_role("dialog")
        name = label.ljust(100, "星")
        if case in ("默认副本", "手填过长"):
            card.get_by_role("button", name="克隆", exact=True).click()
            field = dialog.get_by_label("自定义副本名称")
            confirm = dialog.get_by_role("button", name="确认克隆", exact=True)
            if case == "手填过长":
                field.fill(name + "额")
                field.press("Enter")
                self.assertTrue(confirm.is_disabled(), "过长名称仍可提交")
                self.assertIn("100", dialog.inner_text())
                self.assertFalse(writes)
                return
            auto = field.input_value()
            self.assertTrue(auto.endswith("（自定义副本）"))
            self.assertLessEqual(len(auto), 100, "默认副本名超限")
            dialog.get_by_role("checkbox").uncheck()
            with page.expect_response(lambda r: r.url.endswith("/clone") and r.request.method == "POST") as resp:
                confirm.click()
            self.assertEqual(resp.value.status, 201)
            self.assertEqual(resp.value.json()["recipe"]["name"], auto)
        else:
            if case == "改名":
                card.get_by_role("button", name="编辑自定义配方").click()
                name = label.ljust(100, "序")
            else:
                page.get_by_role("button", name="导入配方", exact=True).click()
            field = dialog.get_by_placeholder("例如：Qwen3-14B 自定义精调版", exact=True)
            field.fill(name + "字" if case == "导入超限" else name)
            submit = dialog.locator('button[form="import-recipe-form"]')
            if case == "导入超限":
                submit.click()
                expect(dialog.get_by_text(re.compile("名称.*100"))).to_be_visible(timeout=1500)
                self.assertFalse(writes, "超限输入不应提交给服务端")
                return
            with page.expect_response(lambda r: r.url.startswith(origin + "/api/recipes/") and
                                      r.request.method in ("PATCH", "POST")) as resp:
                submit.click()
            self.assertTrue(resp.value.ok, resp.value.status)
            self.assertEqual(resp.value.json()["name"], name)
        expect(dialog).to_have_count(0)
        self.assertEqual(len(writes), 1)
        self.assertFalse(errors)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
