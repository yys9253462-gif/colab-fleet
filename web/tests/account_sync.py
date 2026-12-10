"""使用 Python Playwright 和已内嵌前端的二进制验证账号同步：python web/tests/account_sync.py <二进制路径>"""

import json
import os
import secrets
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path

from playwright.sync_api import expect, sync_playwright


def test_batch_sync_feedback(page, ids):
    """一个账号成功、一个账号在同步前消失时，应能看到失败对象和原因。"""
    url = "**/api/accounts/sync-all"
    offline = "已下线演练账号"
    targets = [ids[0], offline]
    page.route(url, lambda route: route.continue_(post_data=json.dumps({"account_ids": targets})))
    button = page.get_by_role("button", name="批量同步", exact=True)
    with page.expect_response(lambda r: r.url.endswith("/api/accounts/sync-all")) as result:
        button.click()
    summary = result.value.json()
    assert result.value.ok and (summary["succeeded"], summary["failed"]) == (1, 1)
    toast = page.get_by_test_id("nexus-toast-stack")
    expect(toast.get_by_text("部分账号同步失败", exact=True)).to_be_visible()
    details = page.get_by_text("查看失败账号（1）", exact=True)
    details.click()
    opened = page.locator("details[open]").filter(has=details)
    expect(opened).to_contain_text(offline)
    expect(opened).to_contain_text("未找到账号")
    assert page.evaluate("document.documentElement.scrollWidth <= innerWidth")
    targets.remove(ids[0])
    button.click()
    expect(toast.get_by_text("批量同步失败", exact=True)).to_be_visible()
    page.unroute(url)
    button.click()
    expect(details).to_have_count(0)
    expect(toast).to_contain_text(f"成功 {len(ids)}")


def test_concurrent_account_sync(page, ids):
    """两个单号同步未结束时，都应继续显示忙碌，先返回的只恢复自己的按钮。"""
    held = []
    pattern = "**/api/accounts/*/sync"
    page.route(pattern, lambda route: held.append(route))
    buttons = page.get_by_role("button", name="同步", exact=True)
    expect(buttons).to_have_count(len(ids))
    for button in (buttons.nth(0), buttons.nth(1)):
        with page.expect_request(lambda r: r.url.endswith("/sync")):
            button.click()
    try:
        expect(buttons.nth(0)).to_be_disabled()
        expect(buttons.nth(1)).to_be_disabled()
        with page.expect_response(lambda r: r.url.endswith("/sync")) as synced:
            held[1].continue_()
        assert synced.value.ok and synced.value.json()["ccu_info"]["current_balance"] == 100
        expect(buttons.nth(1)).to_be_enabled()
        expect(buttons.nth(0)).to_be_disabled()
        held[0].continue_()
        expect(buttons.nth(0)).to_be_enabled()
    finally:
        page.unroute(pattern)


def test_account_form_and_layout(page, _):
    page.get_by_role("button", name="手动建档（演练）", exact=True).click()
    dialog = page.get_by_role("dialog")
    dialog.get_by_role("button", name="保存账号", exact=True).click()
    expect(dialog.get_by_role("alert").first).to_contain_text("请填写账号别名")
    expect(dialog.get_by_role("alert").nth(1)).to_contain_text("邮箱")
    dialog.get_by_role("button", name="关闭弹窗").click()
    expect(dialog).to_have_count(0)
    search = page.get_by_placeholder("搜账号别名、邮箱或备注...")
    search.fill("同步演练1")
    expect(page.get_by_text("同步演练0", exact=True)).to_have_count(0)
    expect(page.get_by_text("同步演练1", exact=True)).to_be_visible()
    search.fill("")
    expect(page.get_by_text("同步演练0", exact=True)).to_be_visible()
    assert page.evaluate("document.documentElement.scrollWidth <= innerWidth")


class AccountSyncBrowserTest(unittest.TestCase):
    def test_account_page(self):
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        origin = f"http://127.0.0.1:{port}"
        with tempfile.TemporaryDirectory() as data, sync_playwright() as pw:
            env = {k: v for k, v in os.environ.items() if not k.upper().startswith("COLAB_NEXUS_")}
            env.update(COLAB_NEXUS_HOST="127.0.0.1", COLAB_NEXUS_MODE="simulation",
                       COLAB_NEXUS_PORT=str(port), COLAB_NEXUS_DATA_DIR=data)
            service = subprocess.Popen([BINARY, "serve"], cwd=data, env=env,
                                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            try:
                api = pw.request.new_context(base_url=origin)
                for _ in range(100):
                    try:
                        if api.get("/api/health", timeout=1000).ok:
                            break
                    except Exception:
                        if service.poll() is not None:
                            self.fail("本地演练实例未启动")
                    time.sleep(.1)
                else:
                    self.fail("本地演练实例未就绪")
                self.assertEqual(api.get("/api/health").json()["mode"], "simulation")
                password = secrets.token_urlsafe(18)
                setup = api.post("/api/auth/setup", data={"password": password})
                self.assertTrue(setup.ok)
                headers = {"Authorization": "Bearer " + setup.json()["access_token"]}
                ids = []
                for i in range(4):
                    account = api.post("/api/accounts", headers=headers, data={
                        "alias": f"同步演练{i}", "email": f"case{i}@example.invalid",
                        "tier": "pro", "role": "compute", "cu_balance": 100,
                    })
                    self.assertTrue(account.ok)
                    ids.append(account.json()["id"])
                api.dispose()
                browser = pw.chromium.launch()
                for width in (1440, 390):
                    context = browser.new_context(viewport={"width": width, "height": 900})
                    login = context.new_page()
                    login.goto(origin + "/#/accounts")
                    login.locator('input[autocomplete="current-password"]').fill(password)
                    login.get_by_role("button", name="进入控制台", exact=True).click()
                    login.wait_for_url("**/#/accounts")
                    login.close()
                    for check in (test_batch_sync_feedback, test_concurrent_account_sync, test_account_form_and_layout):
                        with self.subTest(width=width, scenario=check.__name__):
                            page = context.new_page()
                            errors = []
                            page.on("pageerror", lambda error: errors.append(type(error).__name__))
                            page.on("console", lambda msg: errors.append("console.error") if msg.type == "error" else None)
                            try:
                                page.goto(origin + "/#/accounts")
                                expect(page.get_by_text("同步演练0", exact=True)).to_be_visible()
                                check(page, ids)
                                self.assertFalse(errors, errors)
                            finally:
                                page.close()
                    context.close()
                browser.close()
            finally:
                service.terminate()
                service.wait(timeout=10)


if __name__ == "__main__":
    BINARY = str(Path(sys.argv.pop(1)).resolve(strict=True))
    unittest.main()
