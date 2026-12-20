"""本地演练浏览器回归。密钥策略、聊天回复使用合成回执。"""

import json
import re
import sys
import unittest
from contextlib import contextmanager
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


@contextmanager
def open_panel(browser, origin, password, width, path):
    context = login(browser, width, origin, password)
    try:
        page = context.new_page()
        page.set_default_timeout(7000)
        errors, reads = [], set()
        page.on("pageerror", lambda err: errors.append(type(err).__name__))

        def record(request):
            if request.method == "GET" and request.url.startswith(origin + "/api/"):
                reads.add(request.url[len(origin):])

        page.on("request", record)
        page.goto(origin + "/#/" + path)
        yield page, reads
        assert not errors, "出现浏览器脚本异常"
    finally:
        context.close()


class LayoutAndGatewayTest(unittest.TestCase):
    def test_racer_inputs_and_reads(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (390, 1440):
                with self.subTest(width=width), open_panel(browser, origin, password, width, "racer") as (page, reads):
                    first = page.get_by_title("上移优先级", exact=True).first
                    expect(first).to_be_disabled()
                    tier = page.get_by_role("button", name=re.compile("^T4 "))
                    tier.click()
                    expect(tier).to_have_attribute("aria-pressed", "true")
                    expect(tier).to_contain_text("#4")
                    page.get_by_title("上移优先级", exact=True).last.click()
                    expect(tier).to_contain_text("#3")
                    minimum = page.locator("#racer-min-vram")
                    minimum.fill("12.5")
                    expect(minimum).to_have_value("12.5")
                    rounds = page.locator("#racer-rounds")
                    rounds.fill("-1")
                    expect(page.get_by_text("最大轮数须为 0 至 100000 的整数，填 0 表示持续抢卡。")).to_be_visible()
                    rounds.fill("2")
                    expect(page.get_by_text("最大轮数须为 0 至 100000 的整数，填 0 表示持续抢卡。")).to_be_hidden()
                    self.assertTrue({"/api/accounts", "/api/proxies/overview", "/api/racer/presets",
                                     "/api/racer/tasks?limit=200"} <= reads)

    def test_navigation_focus_and_recipe_search(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (390, 768, 1440):
                with self.subTest(width=width), open_panel(browser, origin, password, width, "recipes") as (page, reads):
                    search = page.get_by_placeholder(re.compile("搜模型名"))
                    expect(search).to_be_visible()
                    if width < 1024:
                        for label in ("打开导航菜单", "更多"):
                            opener = page.get_by_role("button", name=label, exact=True)
                            opener.click()
                            dialog = page.get_by_role("dialog", name="主导航菜单")
                            close = dialog.get_by_role("button", name="关闭菜单")
                            expect(close).to_be_focused()
                            page.keyboard.press("Shift+Tab")
                            expect(dialog.get_by_role("button", name="退出登录")).to_be_focused()
                            page.keyboard.press("Tab")
                            expect(close).to_be_focused()
                            page.keyboard.press("Escape")
                            expect(dialog).to_be_hidden()
                            expect(opener).to_be_focused()
                    page.keyboard.press("/")
                    expect(search).to_be_focused()
                    search.fill("gpt-oss-120b")
                    expect(page.locator("h3[title]")).to_have_count(1)
                    search.press("Escape")
                    expect(search).to_have_value("")
                    expect(search).not_to_be_focused()
                    read_paths = {path.split("?", 1)[0] for path in reads}
                    self.assertTrue({"/api/recipes", "/api/recipes/deployments", "/api/pool/nodes"} <= read_paths)
                    # 部署列表查询须按活跃状态筛选，避免导航与配方页拉取全量历史记录。
                    deployment_reads = [path for path in reads if path.split("?", 1)[0] == "/api/recipes/deployments"]
                    self.assertTrue(deployment_reads)
                    self.assertTrue(
                        all(parse_qs(urlsplit(path).query).get("status") == ["active"] for path in deployment_reads)
                    )

    def test_policy_draft_survives_tab_change(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (390, 1440):
                with self.subTest(width=width), open_panel(browser, origin, password, width, "playground") as (page, reads):
                    key = dict(id="demo", name="示例策略", key_prefix="demo", rate_limit_rpm=60,
                               scopes=["chat"], enabled=True, created_at="2026-01-01T00:00:00Z")
                    saved = []

                    def respond(route):
                        if route.request.method == "GET":
                            route.fulfill(json={"items": [key], "total": 1})
                        elif route.request.method == "PATCH":
                            saved.append(route.request.post_data_json)
                            key.update(saved[-1])
                            route.fulfill(json=key)
                        else:
                            route.abort()

                    page.route("**/api/gateway/keys**", respond)
                    page.get_by_title("打开网关密钥管理、状态码分布与调用流水抽屉").click()
                    dialog = page.get_by_role("dialog")
                    if width < 768:
                        dialog.get_by_role("button", name="编辑", exact=True).click()
                    else:
                        dialog.get_by_title("在线编辑备注、限速、有效期、作用域与模型白名单").click()
                    field = dialog.get_by_placeholder("如 Cherry Studio 主力密钥")
                    expect(field).to_have_value("示例策略")
                    field.fill("新策略")
                    dialog.get_by_label("每分钟限速上限（次/分）").fill("125")
                    dialog.get_by_role("button", name="仅限指定模型").click()
                    models = dialog.get_by_placeholder(re.compile("输入模型标识"))
                    models.fill("demo-A,demo-a,demo-B")
                    models.press("Enter")
                    dialog.get_by_role("button", name="调用明细流水").click()
                    expect(field).to_have_count(0)
                    dialog.get_by_role("button", name="密钥策略与用量统计").click()
                    expect(field).to_have_value("新策略")
                    expect(dialog.get_by_label("移除白名单模型")).to_have_count(2)
                    with page.expect_response(lambda r: r.request.method == "PATCH" and urlsplit(r.url).path == "/api/gateway/keys/demo") as patched:
                        dialog.get_by_role("button", name="保存策略热生效").click()
                    self.assertEqual(parse_qs(urlsplit(patched.value.url).query), {"expected_binding": ["independent"]})
                    self.assertEqual(saved, [dict(name="新策略", rate_limit_rpm=125, allowed_models=["demo-A", "demo-B"])])
                    self.assertTrue({"/api/gateway/keys", "/api/gateway/stats?hours=24",
                                     "/api/gateway/status-breakdown?hours=24",
                                     "/api/gateway/models/metrics?hours=24&limit=8",
                                     "/api/gateway/requests?limit=100&offset=0"} <= reads)

    def test_stream_render_and_export(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (390, 1440):
                with self.subTest(width=width), open_panel(browser, origin, password, width, "playground?tab=chat&model=demo-chat") as (page, _):
                    page.get_by_title("手动粘贴已有统一网关密钥").click()
                    key = page.get_by_label("统一网关接口密钥", exact=True)
                    key.fill("synthetic-test-only")
                    key.press("Enter")
                    chunks = ["<thi", "nk>合成依据</thi", "nk>合成回答"]
                    body = "".join("data: " + json.dumps({"choices": [{"delta": {"content": text}}]}) +
                                   "\n\n" for text in chunks) + "data: [DONE]"
                    page.route("**/v1/chat/completions", lambda r: r.fulfill(content_type="text/event-stream", body=body))
                    entry = page.get_by_placeholder(re.compile("输入测试消息"))
                    entry.fill("合成提问")
                    with page.expect_response(lambda r: r.request.method == "POST" and r.url.endswith("/api/gateway/playground/tasks")):
                        entry.press("Enter")
                    expect(page.get_by_text("合成回答", exact=True).first).to_be_visible()
                    reasoning = page.get_by_text("合成依据", exact=True)
                    expect(reasoning).to_be_hidden()
                    page.get_by_role("button", name=re.compile("深度思考完成")).click()
                    expect(reasoning).to_be_visible()
                    with page.expect_download() as download:
                        page.get_by_role("button", name="导出记录", exact=True).click()
                    content = Path(download.value.path()).read_text(encoding="utf-8")
                    self.assertTrue(all(part in content for part in ("合成提问", "合成依据", "合成回答", "demo-chat")))
                    self.assertNotIn("synthetic-test-only", content)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
