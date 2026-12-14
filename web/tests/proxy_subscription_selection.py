"""本地文件选择和更新目标必须一致。仅在演练面板拦截普通合成订阅的提交。"""
import sys
import unittest
from pathlib import Path
from urllib.parse import urlsplit

from browser_simulation import login, simulation


FIRST = "socks5://alpha.invalid:1080"
SECOND = "socks5://beta.invalid:1080\nsocks5://gamma.invalid:1080"
LINK = "https://subscription.invalid/example"
READ_GATE = """
() => {
  const read = FileReader.prototype.readAsText;
  FileReader.prototype.readAsText = function(file, encoding) {
    const done = this.onload;
    this.onload = event => {
      const finish = () => {
        if (file.name.includes('故障')) this.dispatchEvent(new ProgressEvent('error'));
        else done.call(this, event);
      };
      if (file.name.startsWith('慢')) {
        window.releaseRead = finish;
        document.documentElement.dataset.subscriptionReadHeld = 'yes';
      } else finish();
    };
    return read.call(this, file, encoding);
  };
}
"""


class ProxySubscriptionSelectionTest(unittest.TestCase):
    def test_read_and_update_ownership(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            result = api.get("/api/proxies/overview", headers=headers)
            self.assertTrue(result.ok)
            overview = result.json()
            overview["subscriptions"] = [
                dict(id=key, name=name, source_type="raw", enabled=True, region_count=0,
                     node_count=0, healthy_node_count=0, created_at="", updated_at="")
                for key, name in (("alpha", "演练甲"), ("beta", "演练乙"))
            ]
            overview["total_subscriptions"] = 2
            cases = ("后选先到", "读取期间", "粘贴替代", "切为链接", "跨订阅", "关闭重开", "迟到读取错误",
                     "读取失败重试", "空文件", "文件超限", "取消选文件", "旧更新成功", "旧更新失败")
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in cases:
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check(page, origin, overview, case)
                            finally:
                                page.close()
                finally:
                    context.close()
        self.assertFalse(Path(data).exists())

    def check(self, page, origin, overview, case):
        page.set_default_timeout(4000)
        sent, held, errors = [], [], []
        base = "/api/proxies/subscriptions"
        page.on("pageerror", lambda error: errors.append(str(error)))
        page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
        page.route(origin + "/api/proxies/overview", lambda route: route.fulfill(json=overview))

        def observe(route):
            path = urlsplit(route.request.url).path
            self.assertIn(path, (base, base + "/alpha/content", base + "/beta/content"))
            sent.append((path, route.request.post_data_json))
            if case.startswith("旧更新") and len(sent) == 1:
                held.append(route)
            elif path == base:
                self.assertFalse(sent[-1][1]["auto_test"])
                route.fulfill(json=dict(detected_format_label="合成文本", imported_nodes=1, skipped_total=0))
            else:
                row = next(item for item in overview["subscriptions"] if f'/{item["id"]}/' in path)
                route.fulfill(json=row)

        page.route(origin + base + "**", observe)
        page.goto(origin + "/#/proxies")
        page.evaluate(READ_GATE)
        dialog = page.get_by_role("dialog")
        raw = dialog.locator("textarea")
        picker = dialog.locator('input[type="file"]')
        save = dialog.locator('button[type="submit"]')
        editor = page.get_by_role("button", name="更新正文", exact=True)

        def create():
            page.get_by_role("button", name="新增订阅", exact=True).click()
            dialog.get_by_role("checkbox").uncheck()
            dialog.get_by_role("button", name="粘贴 / 本地文件").click()

        def select(filename, content):
            picker.set_input_files(dict(name=filename, mimeType="text/plain", buffer=content.encode()))
            if filename.startswith("慢"):
                page.locator('html[data-subscription-read-held="yes"]').wait_for(state="attached")
            elif "故障" in filename or not content.strip() or len(content) > 4 * 1024 * 1024:
                dialog.get_by_role("alert").wait_for()
            else:
                dialog.get_by_text(filename, exact=True).wait_for()

        def settle():
            page.evaluate("() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))")

        def release():
            page.evaluate("window.releaseRead()")
            settle()

        def cancel():
            dialog.get_by_role("button", name="取消", exact=True).click()
            dialog.wait_for(state="hidden")

        def submit():
            with page.expect_request(lambda request: urlsplit(request.url).path.startswith(base)):
                save.click()
            dialog.wait_for(state="hidden")

        target, expected = base, SECOND
        if case in ("跨订阅", "关闭重开", "迟到读取错误") or case.startswith("旧更新"):
            editor.first.click()
            if case.startswith("旧更新"):
                raw.fill(FIRST)
                with page.expect_request(origin + base + "/alpha/content"):
                    save.click()
                # 提交期间锁定编辑器，禁止重复提交或切到另一个订阅。
                self.assertTrue(save.is_disabled())
                self.assertTrue(dialog.get_by_role("button", name="取消", exact=True).is_disabled())
                page.keyboard.press("Escape")
                settle()
                self.assertTrue(dialog.is_visible())
                self.assertEqual(raw.input_value(), FIRST)
                self.assertEqual(sent, [(base + "/alpha/content", {"content": FIRST})])
                status = 200 if case == "旧更新成功" else 503
                payload = overview["subscriptions"][0] if status == 200 else {"detail": "甲订阅暂时不可更新"}
                self.assertEqual(len(held), 1)
                with page.expect_response(lambda r: r.url.endswith("/alpha/content") and r.status == status):
                    held[0].fulfill(status=status, json=payload)
                if status == 200:
                    dialog.wait_for(state="hidden")
                else:
                    dialog.get_by_role("alert").wait_for()
                    self.assertIn(payload["detail"], dialog.get_by_role("alert").inner_text())
                    self.assertEqual(raw.input_value(), FIRST)
                    self.assertTrue(save.is_enabled())
                    cancel()
            else:
                select("慢故障甲.txt" if case == "迟到读取错误" else "慢甲.txt", FIRST)
                cancel()
            same = case == "关闭重开"
            editor.nth(0 if same else 1).click()
            dialog.get_by_role("heading", name="更新订阅正文 · " + ("演练甲" if same else "演练乙")).wait_for()
            target = base + ("/alpha/content" if same else "/beta/content")
            if not same:
                self.assertEqual(raw.input_value(), "", "乙订阅带入了甲的旧草稿")
                raw.fill(SECOND)
            if case.startswith("旧更新"):
                settle()
                page.evaluate("""() => Promise.all(document.getAnimations()
                    .filter(a => a.effect.getTiming().iterations === 1)
                    .map(a => a.finished.catch(() => {})))""")
                self.assertTrue(dialog.is_visible(), "甲的旧更新回执关闭了乙的编辑弹窗")
                self.assertEqual(raw.input_value(), SECOND)
            else:
                release()
            self.assertFalse(dialog.get_by_role("alert").is_visible(), "旧回执错误显示到了新弹窗")
            if same:
                self.assertTrue(raw.input_value() == "", "关闭前的读取填入了重开的草稿")
                raw.fill(SECOND)
        else:
            create()
            if case in ("后选先到", "粘贴替代", "切为链接"):
                select("慢甲.txt", FIRST)
                if case == "后选先到":
                    select("乙.txt", SECOND)
                elif case == "粘贴替代":
                    dialog.locator('input[type="text"]').fill("手填备注")
                    raw.fill(SECOND)
                else:
                    dialog.get_by_role("button", name="订阅链接导入").click()
                    dialog.locator('input[type="url"]').fill(LINK)
                release()
            else:
                select("甲.txt", FIRST)
                if case == "取消选文件":
                    with page.expect_file_chooser() as choice:
                        dialog.get_by_role("button", name="读取本地文件").click()
                    choice.value.set_files([])
                    expected = FIRST
                elif case == "读取期间":
                    select("慢乙.txt", SECOND)
                    self.assertTrue(raw.input_value() == "" and not save.is_enabled(), "选择了乙，仍可提交旧正文")
                    release()
                else:
                    filename, text = {"读取失败重试": ("故障.txt", SECOND), "空文件": ("空.txt", ""),
                                      "文件超限": ("超限.txt", "a" * (4 * 1024 * 1024 + 1))}[case]
                    select(filename, text)
                    self.assertTrue(raw.input_value() == "" and not save.is_enabled(), "新文件读取失败后仍可提交旧正文")
                    select("乙.txt", SECOND)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
        submit()
        self.assertEqual(sent[-1][0], target)
        self.assertEqual(len(sent), 2 if case.startswith("旧更新") else 1)
        body = sent[-1][1]
        if case == "切为链接":
            self.assertTrue(body.get("url") == LINK and "raw_content" not in body, "旧读取把新链接改成了文本导入")
        elif target == base:
            self.assertTrue(body.get("raw_content") == expected and "url" not in body, "实际提交的正文不是最后选择的来源")
            name = {"粘贴替代": "手填备注", "取消选文件": "甲", "读取期间": "慢乙"}.get(case, "乙")
            self.assertEqual(body.get("name"), name, "自动备注名未跟随实际读取的文件")
        else:
            self.assertTrue(body == {"content": expected}, "实际更新的正文与该订阅当前草稿不符")
        self.assertFalse([e for e in errors if case != "旧更新失败" or "503" not in e])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
