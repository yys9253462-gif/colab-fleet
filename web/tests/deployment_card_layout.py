"""仅用合成模型回执验证在线模型的布局、密钥显隐与按钮，禁止下发实际操作。"""

import re
import sys
import unittest
from datetime import datetime, timedelta, timezone
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


def models():
    now = datetime.now(timezone.utc).replace(microsecond=0)

    def stamp(hours):
        return (now - timedelta(hours=hours)).isoformat()

    accounts, nodes, items, probes = [], [], [], {}
    for i, (alias, repo, recipe, kind, used, temp, load) in enumerate([
        ("A2", "MiniMaxAI/MiniMax-H3", "MiniMax-H3 音画同步视频旗舰", "video", 46.9, 30, 35),
        ("A6", "OpenUncensored/Qwen4-35B-A3B-Uncensored", "Qwen4-35B-A3B 无审查旗舰版", "chat", 90.0, 44, 61),
    ]):
        label = f"竞速胜出 G4-Blackwell-96GB（{alias}）"
        account = dict(id=alias, alias=alias, cu_balance_reported=True, cu_balance=2046.13 if i == 0 else 845.65,
                       cli_managed=True, cli_web_oauth=False, cu_balance_observed_at=stamp(.1))
        account["cu_balance_observed"] = account["cu_balance"]
        accounts.append(account)
        nodes.append(dict(id="node-race-" + alias, name=label, status="running", account_id=alias,
                          source_type="colab", gpu_type="G4-Blackwell-96GB", vram_used_gb=used, vram_total_gb=95.6,
                          keep_alive_enabled=True, keep_alive_interval_seconds=300, keep_alive_count=135 - 72*i,
                          last_keep_alive_at=stamp(.05), gpu_util_percent=load, gpu_temperature_c=temp,
                          mode="live", created_at=stamp(11.34 - 6*i), cu_per_hour=12.35))
        access = dict(model_name=repo, base_url="https://gateway.example.test/v1", protocol="openai-" + kind,
                      api_key="演练占位内容" + alias, api_key_prefix="演练")
        item = dict(id="sample-" + alias, node_id=nodes[i]["id"], node_name=label, model_name=repo, recipe_name=recipe,
                    status="running", ready_at=stamp(1.7), elapsed_seconds=462 if i == 0 else 75,
                    created_at=stamp(2), mode="live", tuning_protocol=access["protocol"], gateway_access=access,
                    supports_tuning=True, params={}, runtime_tuning={})
        if i:
            item.update(quant_param_key="precision", context_param_key="max_model_len",
                        params=dict(precision="bf16", max_model_len=819200))
        items.append(item)
        probe = dict(deployment_id=item["id"], stage="ready", stage_label="已就绪", ready=True, latency_ms=339 - i*116,
                     gpu_util_percent=load, gpu_temperature_c=temp, vram_used_gb=used, vram_total_gb=95.6,
                     checked_at=stamp(0), mode="live", recent_logs=["演练服务已就绪"])
        if i:
            probe["inference_speed"] = dict(source="vllm_metrics", generation_tokens_per_second=112.4,
                                             prompt_tokens_per_second=3276.8)
        probes[item["id"]] = probe
    return accounts, nodes[::-1], items, probes


def fixture(page, origin):
    accounts, nodes, items, probes = models()
    errors, writes = [], []
    page.on("pageerror", lambda err: errors.append(type(err).__name__))

    def route(r):
        path = urlsplit(r.request.url).path
        if not r.request.url.startswith(origin + "/") or r.request.method != "GET":
            writes.append(r.request.method)
            r.abort()
        elif path == "/api/accounts":
            r.fulfill(json=dict(mode="live", items=accounts))
        elif path == "/api/pool/nodes":
            r.fulfill(json=dict(items=nodes, total=len(nodes), stats=dict(mode="live")))
        elif path == "/api/recipes/deployments":
            r.fulfill(json=dict(items=items, total=len(items), running_count=len(items)))
        elif path.endswith("/live-status"):
            r.fulfill(json=probes[path.split("/")[-2]])
        else:
            r.continue_()

    page.route("**/*", route)
    return errors, writes


class ModelCardLayoutTest(unittest.TestCase):
    def test_model_overview_copy_and_layout(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390, 375):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        page = ctx.new_page()
                        page.set_default_timeout(6000)
                        errors, writes = fixture(page, origin)
                        if width == 375:
                            page.add_init_script("localStorage.setItem('nexus_v2_font_scale', '125')")
                        page.add_init_script("""
                          localStorage.setItem('nexus_v2_privacy','1');
                          Object.defineProperty(navigator, 'clipboard', {value: {
                            writeText: async value => { window.copiedValue = value; }
                          }});
                        """)
                        page.goto(origin + "/#/deployments")
                        cards = page.locator("article.deployment")
                        expect(cards).to_have_count(2)
                        expect(cards.first).to_contain_text("已就绪")
                        for card in (cards.first, cards.nth(1)):
                            expect(card.get_by_text("••••••••", exact=True)).to_be_visible()
                            self.assertNotIn("演练占位内容", card.inner_html())
                        names = page.locator(".node-summary .node-name strong")
                        expect(names).to_have_count(2)
                        self.assertEqual(len(set(names.all_text_contents())), 2)
                        for name in names.all_text_contents():
                            self.assertIn("G4-Blackwell-96GB", name)
                            self.assertNotRegex(name, r"A[26]")
                        cards.first.get_by_role("button", name="复制专属接口密钥", exact=True).click()
                        self.assertTrue(page.evaluate("window.copiedValue === '演练占位内容A2'"))
                        expect(cards.first.get_by_text("••••••••", exact=True)).to_be_visible()
                        page.get_by_title(re.compile(".*隐私.*")).filter(visible=True).first.click()
                        expect(cards.first.get_by_text("演练占位内容A2", exact=True)).to_be_visible()
                        expect(cards.nth(1).get_by_text("演练占位内容A6", exact=True)).to_be_visible()
                        self.assertTrue(all(re.search(r"（A[26]）$", name) for name in names.all_text_contents()))
                        self.assertEqual(cards.first.get_by_role("group", name="显卡运行状态").count(), 1)
                        self.assertEqual(cards.first.get_by_role("group", name="账号与续航").count(), 1)
                        expect(cards.first.get_by_role("progressbar", name="显存占用率")).to_have_attribute("aria-valuenow", "49")
                        expect(cards.nth(1).get_by_role("region", name="推理速度")).to_contain_text("112.4")
                        self.assertTrue(names.evaluate_all(
                            "els => els.every(el => el.scrollWidth <= el.clientWidth + 1)"
                        ), "两张同型号卡的名称末尾应完整显示账号")
                        for target in (page.locator("html"), cards.first, cards.nth(1)):
                            self.assertTrue(target.evaluate("el => el.scrollWidth <= el.clientWidth + 1"))
                        self.assertEqual(errors, [])
                        self.assertEqual(writes, [])
                    finally:
                        ctx.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
