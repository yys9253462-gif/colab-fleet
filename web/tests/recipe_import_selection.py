"""仅在临时演练库导入无执行命令的 JSON 配方，验证读取、编辑与提交的归属。"""

import json
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


READ_GATE = """
() => {
  const read = FileReader.prototype.readAsText;
  FileReader.prototype.readAsText = function(file, encoding) {
    const done = this.onload;
    this.onload = ev => {
      if (file.name === 'held.json') {
        window.releaseRecipe = () => done.call(this, ev);
      } else if (file.name === 'error.json') {
        this.dispatchEvent(new ProgressEvent('error'));
      } else {
        done.call(this, ev);
      }
      document.documentElement.dataset.recipeRead = file.name;
    };
    return read.call(this, file, encoding);
  };
}
"""


class RecipeImportSelectionTest(unittest.TestCase):
    def test_import_uses_latest_selection(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    context.route("**/*", lambda r: r.continue_() if r.request.url.startswith(origin + "/") else r.abort())
                    for case in ("乱序", "读取失败", "空文件", "损坏JSON", "读取中提交", "手动改名", "粘贴信封", "仅工作流", "取消选择"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.verify(page, origin, f"{width}-{case}", case)
                            finally:
                                page.close()
                finally:
                    context.close()
            self.assertEqual(api.get("/api/recipes/deployments", headers=headers).json()["total"], 0)

    def verify(self, page, origin, label, case):
        page.set_default_timeout(5000)
        page.goto(origin + "/#/recipes")
        page.evaluate(READ_GATE)
        page.get_by_role("button", name="导入配方", exact=True).click()
        dialog = page.get_by_role("dialog", name="导入与社区发现模型配方")
        picker = dialog.locator('input[type="file"]')
        name = dialog.get_by_placeholder("例如：Qwen3-14B 自定义精调版", exact=True)
        workflow = dialog.locator('textarea[rows="5"]')
        submit = dialog.locator('button[form="import-recipe-form"]')
        path = origin + "/api/recipes/import"
        submissions = []

        def observe(request):
            if request.url == path and request.method == "POST":
                body = request.post_data_json
                submissions.append((body["name"], body["workflow_json"]["port"]))

        page.on("request", observe)

        def envelope(index):
            return json.dumps({"name": f"{label}-{index}", "category": "custom",
                               "workflow_json": {"port": 8100 + index}}, ensure_ascii=False)

        def select(filename, content):
            page.evaluate("delete document.documentElement.dataset.recipeRead")
            picker.set_input_files({"name": filename, "mimeType": "application/json", "buffer": content.encode()})
            page.locator(f'html[data-recipe-read="{filename}"]').wait_for(state="attached")

        def release():
            page.evaluate("""async () => {
                window.releaseRecipe();
                await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
            }""")

        select("first.json", envelope(1))
        expect(name).to_have_value(f"{label}-1")
        wanted = f"{label}-2", 8102
        if case in ("读取失败", "空文件", "损坏JSON"):
            bad = {"读取失败": ("error.json", envelope(2)), "空文件": ("empty.json", ""), "损坏JSON": ("bad.json", "{")}
            select(*bad[case])
            self.assertTrue(submit.is_disabled(), "换件失败后仍可提交前一份模板")
            expect(dialog.get_by_role("alert")).to_be_visible()
            self.assertEqual(submissions, [])
            select("retry.json", envelope(2))
        elif case == "仅工作流":
            select("workflow.json", '{"port": 8102}')
            wanted = f"{label}-1", 8102
        elif case == "取消选择":
            picker.set_input_files([])
            wanted = f"{label}-1", 8101
        else:
            select("held.json", envelope(3))
            if case == "乱序":
                select("new.json", envelope(2))
            elif case == "读取中提交":
                self.assertTrue(submit.is_disabled(), "读取新文件时仍可导入旧模板")
                dialog.locator("form").evaluate("form => form.requestSubmit()")
                wanted = f"{label}-3", 8103
            elif case == "手动改名":
                name.fill(f"{label}-手填")
                wanted = f"{label}-手填", 8101
            else:
                workflow.fill(envelope(2))
                workflow.blur()
            release()
        expect(submit).to_be_enabled()
        with page.expect_response(lambda r: r.url == path and r.request.method == "POST") as saved:
            submit.click()
        self.assertTrue(saved.value.ok, saved.value.status)
        self.assertEqual(submissions, [wanted], "实际提交与最后一次选择或手动编辑不符")
        result = saved.value.json()
        self.assertEqual((result["name"], result["workflow_json"]["port"]), wanted)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
