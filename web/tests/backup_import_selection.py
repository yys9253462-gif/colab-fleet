"""用本地演练导出的正常快照验证备份读取与还原确认的归属。"""

import copy
import json
import re
import sys
import unittest
from pathlib import Path

from browser_simulation import login, simulation


READ_GATE = """
() => {
  const read = FileReader.prototype.readAsText;
  FileReader.prototype.readAsText = function(file, encoding) {
    const owner = this;
    const onload = owner.onload;
    owner.onload = ev => {
      if (file.name.startsWith('延迟')) {
        window.deliverBackup = () => onload.call(owner, ev);
        document.documentElement.dataset.backupHeld = 'yes';
      } else if (file.name === '重试.json' && !window.failedBackupRead) {
        window.failedBackupRead = true;
        owner.dispatchEvent(new ProgressEvent('error'));
      } else {
        onload.call(owner, ev);
      }
    };
    return read.call(owner, file, encoding);
  };
}
"""


class BackupImportSelectionTest(unittest.TestCase):
    def test_file_and_confirmation_ownership(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            saved = api.get("/api/system/backup", headers=headers)
            self.assertTrue(saved.ok)
            base = saved.json()
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("选新文件", "乱序与确认", "清空", "粘贴", "读取失败", "文件超限", "取消与恢复重试"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check(page, origin, api, headers, base, case)
                            finally:
                                page.close()
                finally:
                    context.close()
        self.assertFalse(Path(data).exists())

    def check(self, page, origin, api, headers, base, case):
        page.set_default_timeout(5000)
        docs = {}
        for key, month in (("甲", 1), ("乙", 2), ("丙", 3)):
            obj = copy.deepcopy(base)
            obj["exported_at"] = f"2026-{month:02d}-01T00:00:00Z"
            obj["settings"]["site_title"] = "演练来源" + key
            obj["workbench_snippets"] = [
                dict(id=f"example-{i}", title=f"普通书签{i}", category="general", command="pwd")
                for i in range(month)]
            docs[key] = json.dumps(obj, ensure_ascii=False, indent=2)
        submissions, payloads, errors = [], [], []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)

        def observe(route):
            if route.request.method == "POST":
                payload = route.request.post_data_json
                payloads.append(payload)
                submissions.append(payload["settings"]["site_title"])
                if case == "取消与恢复重试" and len(submissions) == 1:
                    route.fulfill(status=503, json={"detail": "本地恢复暂时不可用"})
                    return
            route.continue_()

        page.route(origin + "/api/system/backup", observe)
        page.goto(origin + "/#/settings?tab=backup")
        page.evaluate(READ_GATE)
        panel = page.locator("section").filter(has=page.get_by_role("heading", name="导入备份并原子恢复"))
        picker = panel.locator('input[type="file"]')
        raw = panel.locator("textarea")
        restore = panel.get_by_role("button", name="确认并原子恢复上方配置快照")
        dialog = page.get_by_role("dialog", name="确认原子恢复脱敏配置快照")

        def choose(key, filename, oversized=False):
            content = b" " * (2 * 1024 * 1024 + 1) if oversized else docs[key].encode("utf-8")
            picker.set_input_files({"name": filename, "mimeType": "application/json", "buffer": content})
            if filename.startswith("延迟"):
                page.locator('html[data-backup-held="yes"]').wait_for(state="attached", timeout=4000)

        def release():
            page.evaluate("""async () => {
              deliverBackup();
              await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
            }""")

        def confirm(status=200):
            dialog.get_by_role("checkbox").check()
            with page.expect_response(lambda r: r.url.endswith("/api/system/backup") and r.request.method == "POST") as send:
                dialog.get_by_role("button", name="确认执行原子恢复").click()
            self.assertEqual(send.value.status, status)
            if status == 200:
                dialog.wait_for(state="hidden")

        def opened(key):
            restore.click()
            count = len(json.loads(docs[key])["workbench_snippets"])
            dialog.get_by_text(re.compile(rf"书签.*{count} 条")).wait_for()

        expected = None
        if case == "乱序与确认":
            choose("甲", "延迟甲.json")
            transfer = page.evaluate_handle("""text => {
                const data = new DataTransfer();
                data.items.add(new File([text], '乙.json', {type:'application/json'}));
                return data;
            }""", docs["乙"])
            try:
                panel.dispatch_event("drop", {"dataTransfer": transfer})
            finally:
                transfer.dispose()
            opened("乙")
            dialog.get_by_role("checkbox").check()
            release()
            confirm()
            expected = "乙"
        else:
            choose("甲", "甲.json")
            restore.wait_for()
            if case in ("选新文件", "清空", "粘贴"):
                choose("乙", "延迟乙.json")
                if case == "选新文件":
                    if restore.is_visible() and restore.is_enabled():
                        restore.click()
                        confirm()
                        self.fail(f"已选择乙，但等待时实际提交了 {submissions}")
                    self.assertEqual(raw.input_value(), "")
                    release()
                    expected = "乙"
                elif case == "清空":
                    panel.get_by_role("button", name="清空", exact=True).click()
                    release()
                    self.assertFalse(bool(raw.input_value()), "清空后的迟到读取重新填入了旧文件")
                else:
                    raw.fill(docs["丙"])
                    release()
                    self.assertEqual(json.loads(raw.input_value())["settings"]["site_title"], "演练来源丙")
                    self.assertFalse(panel.get_by_text("延迟乙.json", exact=True).is_visible())
                    expected = "丙"
            elif case in ("读取失败", "文件超限"):
                filename = "重试.json" if case == "读取失败" else "超限乙.json"
                choose("乙", filename, oversized=case == "文件超限")
                self.assertFalse(bool(raw.input_value()), "新文件读取失败后仍保留上一快照")
                self.assertFalse(restore.is_visible() and restore.is_enabled())
                self.assertTrue(panel.get_by_role("alert").is_visible(), "文件读取失败需要显示错误")
                choose("乙", filename)
                expected = "乙"
            else:
                picker.set_input_files([])
                self.assertTrue(raw.input_value() == docs["甲"], "取消文件选择应保留原草稿")
                opened("甲")
                dialog.get_by_role("checkbox").check()
                dialog.get_by_role("button", name="取消", exact=True).click()
                dialog.wait_for(state="hidden")
                self.assertEqual(submissions, [])
                opened("甲")
                self.assertFalse(dialog.get_by_role("checkbox").is_checked())
                confirm(503)
                page.get_by_test_id("nexus-toast-stack").get_by_text("本地恢复暂时不可用", exact=True).wait_for()
                confirm()
                expected = "甲"
            if expected and case != "取消与恢复重试":
                opened(expected)
                confirm()
        if expected:
            self.assertEqual(submissions, ["演练来源" + expected] * (2 if case == "取消与恢复重试" else 1))
            self.assertTrue(all(obj == json.loads(docs[expected]) for obj in payloads), "提交内容与确认的完整快照不一致")
            self.assertEqual(api.get("/api/settings", headers=headers).json()["site_title"], "演练来源" + expected)
        else:
            self.assertEqual(submissions, [])
            self.assertFalse(restore.is_visible() and restore.is_enabled())
        self.assertFalse([e for e in errors if not e.startswith("Failed to load resource: the server responded with a status of 503")])
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
