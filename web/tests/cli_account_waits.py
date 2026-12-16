"""原生命令行接入等待与取消。只使用演练账号页和受控回环回执，不运行 CLI。"""
import re
import sys
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from urllib.parse import urlencode, urlsplit
from uuid import uuid4

from browser_simulation import login, simulation


GATE = """() => {
  const read = Response.prototype.text;
  window.cliReceipts = {};
  Response.prototype.text = async function() {
    const result = await read.call(this);
    const tag = this.headers.get('X-Fixture-Wait');
    if (tag) {
      await new Promise(done => {
        cliReceipts[tag] = done;
        document.documentElement.setAttribute('data-cli-' + tag, 'ready');
      });
    }
    return result;
  };
}"""


class CLIAccountWaitTest(unittest.TestCase):
    def test_close_resume_and_cancel_receipts(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            self.assertEqual(urlsplit(origin).hostname, "127.0.0.1")
            self.assertEqual(api.get("/api/health").json()["mode"], "simulation")
            for width in (1440, 390):
                for case in ("创建旧成功", "创建旧失败", "启动旧成功", "启动旧失败", "恢复旧成功", "再生成旧失败",
                             "换名失败重试", "释放失败重试", "启动失败重试", "兑换等待防重"):
                    with self.subTest(width=width, case=case):
                        ctx = login(browser, width, origin, password)
                        try:
                            self.check(ctx.new_page(), origin, case)
                        finally:
                            ctx.close()
            self.assertEqual(api.get("/api/accounts", headers=headers).json()["total"], 0)
        self.assertFalse(Path(data).exists())

    def check(self, page, origin, case):
        ids = ["cli-" + uuid4().hex for _ in range(2)]
        aliases = ["回环甲", "回环乙"]
        retry_reason = "本地演练暂缓启动"
        cancel_reason = "本地演练暂缓释放"
        first_stage = 2 if case.startswith(("恢复", "再生成")) else 1
        creates, starts, deletes, codes, outside, errors = [], [], [], [], [], []
        base = "/api/accounts/cli/environments"
        def block(route):
            outside.append(True)
            route.abort()

        def respond(route):
            path = urlsplit(route.request.url).path
            method = route.request.method
            status, wait = 200, ""
            if path == base and method == "POST":
                alias = route.request.post_data_json.get("alias")
                creates.append(alias)
                owner = ids[aliases.index(alias)]
                body = dict(environment_id=owner, expires_at=(datetime.now(timezone.utc) + timedelta(minutes=20)).isoformat(),
                            terminal_command=f"colab-nexus cli-login --environment {owner}")
                if case.startswith("创建") and len(creates) == 1:
                    wait = "old"
                    if case.endswith("失败"):
                        status, body = 502, {"detail": "旧创建已结束"}
            else:
                owner = path[len(base) + 1:].split("/", 1)[0]
                self.assertIn(owner, ids)
                if path.endswith("/login/start") and method == "POST":
                    starts.append((owner, bool(route.request.post_data_json.get("force_restart"))))
                    n = len(starts)
                    if case in ("释放失败重试", "兑换等待防重"):
                        # 仅满足官方链接外观校验的临时参数，既不打开也不记录完整地址。
                        fields = dict(response_type="code", client_id=uuid4().hex, scope="fixture",
                                      redirect_uri=origin + "/unused")
                        body = dict(status="authenticating", auth_url="https://accounts.google.com/o/oauth2/v2/auth?" + urlencode(fields))
                    elif case.startswith(("启动旧", "恢复旧", "再生成旧")) and n == first_stage:
                        wait = "old"
                        if case.endswith("成功"):
                            body = dict(status="registered", message="过时的接入回执")
                        else:
                            status, body = 502, {"detail": "过时的接入错误"}
                    elif starts[-1][1] and n > (first_stage if "旧" in case and not case.startswith("创建") else 0):
                        body = dict(status="registered", message="合成接入核验完成")
                    else:
                        status, body = 502, {"detail": retry_reason}
                        if case.startswith("启动旧") and n == 2:
                            wait = "current"
                elif path.endswith("/status") and method == "GET":
                    body = dict(status="authenticating", login_revision=0)
                elif path.endswith("/login") and method == "DELETE":
                    deletes.append(owner)
                    if len(deletes) == 1:
                        status, body = 503, {"detail": cancel_reason}
                    else:
                        body = dict(ok=True)
                elif path.endswith("/login/code") and method == "POST" and case == "兑换等待防重":
                    codes.append(owner)
                    body, wait = dict(status="registered", message="合成接入核验完成"), "current"
                else:
                    errors.append("不应出现的接入请求")
                    status, body = 400, {"detail": "未知演练操作"}
            route.fulfill(status=status, json=body, headers={"X-Fixture-Wait": wait} if wait else {})

        page.set_default_timeout(4500)
        page.on("pageerror", lambda _: errors.append("浏览器脚本出错"))
        page.context.route(re.compile(r"^https?://(?!127\.0\.0\.1:)"), block)
        # 演练服务本身不展示 CLI 入口。仅在此标签页模拟真实模式的空账号列表，
        # 所有 CLI 路由仍由受控回执接管，外部请求仍拦截，演练库和模式保持不变。
        page.route(origin + "/api/accounts", lambda route: route.fulfill(json={
            "items": [], "total": 0, "mode": "live", "active_balance": 0,
            "expiring_soon_cu": 0, "total_balance": 0
        }))
        page.route(origin + "/api/accounts/cli/**", respond)
        page.goto(origin + "/#/accounts")
        page.evaluate(GATE)
        dialog = page.get_by_role("dialog", name="Colab CLI 原生授权")
        close = dialog.get_by_role("button", name="关闭", exact=True)
        submit = dialog.locator('button[form="colab-cli-account"]')
        name = dialog.get_by_label("账号别名", exact=True)
        feedback = dialog.get_by_role("status")

        def open_dialog():
            page.get_by_role("button", name="原生命令行授权", exact=True).first.click()
            dialog.wait_for()

        def held(tag):
            page.locator(f'html[data-cli-{tag}="ready"]').wait_for(state="attached")

        def release(tag):
            page.evaluate("""async tag => { cliReceipts[tag]();
              await new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r))); }""", tag)

        def dismiss():
            self.assertTrue(close.is_enabled(), "等待创建或获取官方链接时整个弹窗被锁，用户不能退出")
            if case.startswith("恢复"):
                page.keyboard.press("Escape")
            else:
                close.click()
            dialog.wait_for(state="hidden")

        def retry():
            dialog.get_by_role("button", name="重新生成官方授权链接", exact=True).click()
            dialog.wait_for(state="hidden")
            page.get_by_text("合成接入核验完成", exact=True).wait_for()

        open_dialog()
        name.fill(aliases[0])
        submit.click()
        if case in ("换名失败重试", "释放失败重试"):
            if case == "换名失败重试":
                feedback.filter(has_text=retry_reason).wait_for()
                action = dialog.get_by_role("button", name="换个别名", exact=True)
            else:
                dialog.locator("details summary").click()
                action = dialog.get_by_role("button", name="释放网页链接", exact=True)
            with page.expect_response(lambda r: r.request.method == "DELETE" and r.status == 503):
                action.click()
            page.evaluate("() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))")
            self.assertTrue(feedback.filter(has_text=cancel_reason).is_visible(), "未确认释放成功却丢弃了原环境或提示已释放")
            self.assertTrue(dialog.get_by_text("正在绑定：" + aliases[0], exact=True).is_visible())
            with page.expect_response(lambda r: r.request.method == "DELETE" and r.ok):
                action.click()
            if case == "换名失败重试":
                name.wait_for()
            else:
                feedback.filter(has_text="已释放").wait_for()
                self.assertFalse(action.is_visible())
            self.assertEqual(deletes, [ids[0], ids[0]])
        elif case == "启动失败重试":
            feedback.filter(has_text=retry_reason).wait_for()
            retry()
            self.assertEqual(starts, [(ids[0], False), (ids[0], True)])
        elif case == "兑换等待防重":
            dialog.get_by_placeholder(re.compile("粘贴谷歌页面显示")).fill(uuid4().hex)
            submit.click()
            held("current")
            self.assertTrue(submit.is_disabled())
            release("current")
            dialog.wait_for(state="hidden")
            self.assertEqual(codes, [ids[0]])
        else:
            if first_stage == 2:
                feedback.filter(has_text=retry_reason).wait_for()
                if case.startswith("恢复"):
                    dismiss()
                    open_dialog()
                else:
                    submit.click()
            held("old")
            dismiss()
            open_dialog()
            if case.startswith("创建"):
                name.fill(aliases[1])
                submit.click()
            if case.startswith("启动旧"):
                held("current")
                release("old")
                self.assertTrue(dialog.is_visible() and submit.is_disabled(), "旧回执关闭了新窗口或解除了当前等待")
                release("current")
            else:
                feedback.filter(has_text=retry_reason).wait_for()
                release("old")
            owner = 1 if case.startswith("创建") else 0
            self.assertTrue(dialog.get_by_text("正在绑定：" + aliases[owner], exact=True).is_visible())
            self.assertTrue(feedback.filter(has_text=retry_reason).is_visible(), "先前请求覆盖了新一轮的反馈")
            self.assertFalse(page.get_by_text("过时的接入回执", exact=True).is_visible())
            retry()
            self.assertEqual(creates, aliases if owner == 1 else aliases[:1])
            self.assertFalse(deletes, "关闭界面不应向服务端发起释放操作")
            self.assertEqual(starts[-1], (ids[owner], True))
            self.assertTrue(all(key == ids[owner] for key, _ in starts))
        self.assertFalse(errors or outside)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
