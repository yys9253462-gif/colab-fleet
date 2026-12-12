"""演练模式下验证账号迁移文件、会话和隐私开关。所有账号均无授权凭证。"""
import json
import secrets
import sys
import unittest
from contextlib import contextmanager

from playwright.sync_api import expect

from browser_simulation import login, simulation
from session_tab_sync import sign_in, sign_out


EXPORT = "/api/accounts/credentials/export"
IMPORT = "/api/accounts/credentials/import"
ALIAS = "迁移演练账号"


def select_file(chooser, name, data):
    chooser.set_input_files({"name": name, "mimeType": "application/json", "buffer": data})


def delay_response(page, path):
    # 延迟交付已经成功返回的响应，覆盖仅中断网络还不够的情况。
    page.evaluate("""path => {
        const text = Response.prototype.text;
        Response.prototype.text = async function() {
            const value = await text.call(this);
            if (!this.url.endsWith(path)) return value;
            Response.prototype.text = text;
            return new Promise(resolve => {
                window.deliver = () => resolve(value);
                document.documentElement.dataset.receipt = 'ready';
            });
        };
    }""", path)


@contextmanager
def target(width):
    with simulation(BINARY) as (origin, pwd, browser, api, headers, _):
        ctx = login(browser, width, origin, pwd)
        try:
            page = ctx.new_page()
            page.set_default_timeout(10000)
            page.goto(origin + "/#/settings?tab=backup")
            panel = page.locator("section").filter(has=page.get_by_role("heading", name="导入账号凭证"))
            expect(panel).to_be_visible()
            yield page, panel, panel.locator('input[type=file]'), panel.get_by_role(
                "button", name="导入账号", exact=True), origin, pwd, api, headers
        finally:
            ctx.close()


class AccountTransferTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.passphrase = secrets.token_urlsafe(18)
        cls.files = {}
        for label in ("甲", "乙"):
            with simulation(BINARY) as (origin, pwd, browser, api, headers, _):
                acc = {"alias": ALIAS + label, "email": f"transfer-{len(cls.files)}@example.invalid",
                       "cu_balance": 7.25, "role": "compute", "tier": "free"}
                assert api.post("/api/accounts", headers=headers, data=acc).ok
                ctx = login(browser, 1440, origin, pwd)
                try:
                    page = ctx.new_page()
                    page.goto(origin + "/#/settings?tab=backup")
                    with page.expect_download() as downloaded:
                        page.get_by_role("button", name="导出账号文件").click()
                    try:
                        blob = downloaded.value.path().read_bytes()
                        assert json.loads(blob)["payload"]["accounts"][0]["alias"] == acc["alias"]
                        cls.files[label] = blob
                    finally:
                        downloaded.value.delete()
                finally:
                    ctx.close()
                if label == "甲":
                    encrypted = api.post(EXPORT, headers=headers, data={"passphrase": cls.passphrase})
                    assert encrypted.ok and encrypted.json()["encrypted"]
                    cls.encrypted = encrypted.json()["bundle"].encode()

    def test_only_most_recent_selection_is_imported(self):
        for width in (1440, 390):
            with self.subTest(width=width), target(width) as (page, panel, chooser, submit, *_):
                page.evaluate("""() => {
                    const read = FileReader.prototype.readAsText;
                    FileReader.prototype.readAsText = function(file, ...args) {
                        if (file.name !== '甲.json') return read.call(this, file, ...args);
                        window.resumeRead = () => new Promise(resolve => {
                            this.addEventListener('loadend', () => resolve(), {once: true});
                            read.call(this, file, ...args);
                        });
                    };
                }""")
                select_file(chooser, "甲.json", self.files["甲"])
                select_file(chooser, "乙.json", self.files["乙"])
                expect(submit).to_be_enabled()
                page.evaluate("window.resumeRead()")
                with page.expect_response("**" + IMPORT) as imported:
                    submit.click()
                self.assertEqual(imported.value.json()["items"][0]["alias"], ALIAS + "乙")
                expect(panel.get_by_text("乙.json", exact=True)).to_be_visible()
                expect(panel.get_by_text("已导入", exact=True)).to_be_visible()

    def test_rejected_or_unreadable_file_clears_previous_selection(self):
        for cause in ("过大", "读取错误"):
            with self.subTest(cause=cause), target(390) as (page, panel, chooser, submit, *_):
                select_file(chooser, "旧.json", self.files["甲"])
                expect(submit).to_be_enabled()
                if cause == "过大":
                    chooser.evaluate("""input => {
                        const data = new DataTransfer();
                        data.items.add(new File([], '大文件.json'));
                        input.files = data.files;
                        Object.defineProperty(input.files[0], 'size', {value: 60 * 1024 * 1024 + 1});
                        input.dispatchEvent(new Event('change', {bubbles:true}));
                    }""")
                else:
                    page.evaluate("""() => {
                        FileReader.prototype.readAsText = function() { this.dispatchEvent(new Event('error')) };
                    }""")
                    select_file(chooser, "坏文件.json", b"{}")
                self.assertTrue(submit.is_disabled())
                expect(panel.get_by_text("旧.json", exact=True)).to_have_count(0)
                expect(page.get_by_test_id("nexus-toast-stack")).to_contain_text(
                    "文件过大" if cause == "过大" else "读取失败")

    def test_selection_locked_until_matching_receipt(self):
        for width in (1440, 390):
            with self.subTest(width=width), target(width) as (page, panel, chooser, submit, *_):
                select_file(chooser, "甲.json", self.files["甲"])
                delay_response(page, IMPORT)
                submit.click()
                expect(page.locator("html")).to_have_attribute("data-receipt", "ready")
                try:
                    self.assertTrue(chooser.is_disabled())
                finally:
                    page.evaluate("window.deliver()")
                expect(panel.get_by_text("甲.json", exact=True)).to_be_visible()
                expect(panel.get_by_text("已导入", exact=True)).to_be_visible()
                expect(chooser).to_be_enabled()
                select_file(chooser, "乙.json", self.files["乙"])
                expect(panel.get_by_text("乙.json", exact=True)).to_be_visible()
                expect(panel.get_by_text("已导入", exact=True)).to_have_count(0)

    def test_export_dropped_after_logout_replacement_or_unmount(self):
        for case, width in (("退出", 1440), ("退出", 390), ("另一页重新登录", 390), ("离开面板", 1440)):
            with self.subTest(case=case, width=width), target(width) as (
                    page, panel, _, _, origin, pwd, api, headers):
                self.assertTrue(api.post("/api/accounts", headers=headers, data={
                    "alias": ALIAS, "email": "test@example.invalid", "cu_balance": 4}).ok)
                delay_response(page, EXPORT)
                page.evaluate("""() => {
                    window.downloads = 0;
                    HTMLAnchorElement.prototype.click = function() { if (this.download) window.downloads++ };
                }""")
                page.get_by_role("button", name="导出账号文件").click()
                expect(page.locator("html")).to_have_attribute("data-receipt", "ready")
                if case == "退出":
                    sign_out(page, width)
                elif case == "另一页重新登录":
                    other = page.context.new_page()
                    other.goto(origin + "/#/accounts")
                    sign_out(other, width)
                    expect(page.locator('input[autocomplete="current-password"]')).to_be_visible()
                    sign_in(other, pwd)
                    expect(panel).to_be_visible()
                else:
                    page.get_by_role("tab", name="常规与关于").click()
                    expect(panel).to_have_count(0)
                page.evaluate("""() => {
                    window.deliver();
                    return new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done)));
                }""")
                self.assertEqual(page.evaluate("window.downloads"), 0)
                expect(page.get_by_test_id("nexus-toast-stack")).not_to_contain_text("已导出")

    def test_alias_and_warning_follow_privacy_switch(self):
        for width in (1440, 390):
            with self.subTest(width=width), target(width) as (page, panel, chooser, submit, *_):
                def warning(route):
                    response = route.fetch()
                    result = response.json()
                    result["warnings"].append(f"账号「{ALIAS}甲」原绑定的存储账号不在本机。")
                    route.fulfill(response=response, json=result)

                page.route("**" + IMPORT, warning, times=1)
                enable = page.get_by_role("button", name="开启隐私打码", exact=True)
                disable = page.get_by_role("button", name="关闭隐私打码", exact=True)
                if enable.count():
                    enable.first.click()
                expect(disable.first).to_be_visible()
                select_file(chooser, "甲.json", self.files["甲"])
                submit.click()
                expect(panel.get_by_text("已导入", exact=True)).to_be_visible()
                self.assertNotIn(ALIAS + "甲", panel.inner_text())
                expect(panel).to_contain_text("迁移****甲")
                disable.first.click()
                expect(panel).to_contain_text(ALIAS + "甲")
                expect(panel.locator("li").last).to_contain_text(ALIAS + "甲")
                enable.first.click()
                expect(panel).not_to_contain_text(ALIAS + "甲")
                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))

    def test_encrypted_file_and_repeat_import(self):
        with target(390) as (page, panel, chooser, submit, *_):
            select_file(chooser, "加密.json", self.encrypted)
            password = panel.locator('input[type="password"]')
            expect(password).to_be_visible()
            expect(submit).to_be_disabled()
            password.fill(self.passphrase)
            submit.click()
            expect(panel.get_by_text("已导入", exact=True)).to_be_visible()
            self.assertFalse(password.input_value())
            expect(submit).to_be_disabled()
            select_file(chooser, "明文.json", self.files["甲"])
            expect(password).to_have_count(0)
            submit.click()
            expect(panel.get_by_text("已跳过", exact=True)).to_be_visible()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
