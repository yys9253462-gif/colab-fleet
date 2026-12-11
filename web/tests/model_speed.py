"""在线模型生成速度在桌面与手机上的显示、刷新和部署隔离。"""

import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


class ModelSpeedBrowserTest(unittest.TestCase):
    def test_model_speed(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        self.check_card(context, origin, width)
                    finally:
                        context.close()

    def check_card(self, context, origin, width):
        page = context.new_page()
        errors = []
        page.on("pageerror", lambda e: errors.append(str(e)))
        deps = []
        probes = {}
        for name, protocol in (("qwen-speed", "openai-chat"), ("llama-speed", "openai-chat"),
                               ("tts-speed", "audio-speech")):
            dep = dict(id=name, node_id="shared-node", status="running", mode="live",
                       model_name=name, recipe_name=name, node_name="演练显卡",
                       created_at="2026-12-10T01:00:00Z", ready_at="2026-12-10T01:03:00Z",
                       tuning_protocol=protocol)
            deps.append(dep)
            probes[name] = dict(deployment_id=name, model_name=name, ready=True, stage="ready",
                                checked_at="2026-12-11T01:02:03Z", recent_logs=[])
        probes["qwen-speed"]["inference_speed"] = dict(source="vllm_metrics",
            generation_tokens_per_second=189.54, prompt_tokens_per_second=6944)
        probes["llama-speed"]["inference_speed"] = dict(source="llamacpp_metrics",
            generation_tokens_per_second=47.3)
        page.route(re.compile(re.escape(origin + "/api/recipes/deployments") + r"(?:\?.*)?$"),
                   lambda route: route.fulfill(json={"items": deps, "total": len(deps)}))
        def live_reply(route):
            response = probes[route.request.url.split("/")[-2]]
            if response is None:
                route.fulfill(status=503, json={"detail": "节点暂时不可达"})
            else:
                route.fulfill(json=response)

        page.route("**/api/recipes/deployments/*/live-status", live_reply)
        page.goto(origin + "/#/deployments")

        def model_card(name):
            return page.locator("article").filter(has_text=name)

        def refresh(name):
            path = f"/api/recipes/deployments/{name}/live-status"
            with page.expect_response(lambda res: res.url.endswith(path)):
                model_card(name).get_by_role("button", name="刷新负载", exact=True).click()

        card = model_card("qwen-speed")
        speed = card.get_by_role("region", name="推理速度")
        expect(speed).to_be_visible(timeout=2500)
        expect(speed).to_contain_text("vLLM")
        expect(speed).to_contain_text("189.5")
        expect(speed).to_contain_text("6,944")
        expect(speed.locator("time")).to_have_attribute("datetime", "2026-12-11T01:02:03Z")
        bounds = speed.bounding_box()
        self.assertGreaterEqual(bounds["x"], 0)
        self.assertLessEqual(bounds["x"] + bounds["width"], width)
        self.assertTrue(speed.evaluate("(el) => el.scrollWidth <= el.clientWidth + 1"))
        llama = model_card("llama-speed").get_by_role("region", name="推理速度")
        expect(llama).to_contain_text("llama.cpp")
        expect(llama).to_contain_text("47.3")
        expect(llama).to_contain_text("—")
        expect(model_card("tts-speed").get_by_role("region", name="推理速度")).to_have_count(0)

        trend = speed.get_by_role("img", name=re.compile("生成速度趋势"))
        llama_trend = llama.get_by_role("img", name=re.compile("生成速度趋势"))
        expect(trend).to_have_count(0)

        # 旧 llama.cpp 的请求计时需标明回执时间，不能把再次刷新的时刻当作请求完成时刻。
        reply_time = "2026-12-10T23:50:00Z"
        probes["llama-speed"]["inference_speed"] = dict(source="llamacpp_response",
            sampled_at=reply_time, generation_tokens_per_second=43.6)
        refresh("llama-speed")
        expect(llama).to_contain_text("最近一次有计时的请求")
        expect(llama.locator("time")).to_have_attribute("datetime", reply_time)
        expect(llama.locator("time")).to_contain_text("请求完成")

        expect(llama_trend).to_have_count(0)
        # 刷新探针的时间变化，但仍是同一条回执，不能凭空增加趋势点。
        probes["llama-speed"]["checked_at"] = "2026-12-11T02:00:00Z"
        refresh("llama-speed")
        expect(llama_trend).to_have_count(0)
        expect(llama.locator("time")).to_have_attribute("datetime", reply_time)

        # 刷新只更新所选部署；零值是有效读数，缺失阶段不以零补齐。
        probe = probes["qwen-speed"]
        probe["inference_speed"] = dict(source="vllm_metrics", generation_tokens_per_second=0)
        probe["checked_at"] = "2026-12-11T02:08:00Z"
        refresh("qwen-speed")
        expect(speed.locator("strong")).to_have_text("0")
        expect(speed).to_contain_text("—")
        expect(speed.locator("time")).to_have_attribute("datetime", probe["checked_at"])
        expect(llama).to_contain_text("43.6")
        expect(llama_trend).to_have_count(0)
        expect(trend).to_be_visible()
        expect(trend).to_have_attribute("aria-label", re.compile("2 次观测.*0–189.5 token/s"))
        self.assertTrue(speed.evaluate("(el) => el.scrollWidth <= el.clientWidth + 1"))

        probes["qwen-speed"] = None
        refresh("qwen-speed")
        expect(trend).to_have_count(0)
        expect(speed.locator("strong")).to_have_count(0)
        probes["qwen-speed"] = probe
        probe["checked_at"] = "2026-12-11T02:09:03Z"
        refresh("qwen-speed")
        expect(speed.locator("strong")).to_have_text("0")
        expect(trend).to_have_count(0)

        # 引擎重启或本次未提供统计时，清掉上次的速度，不把历史读数放在新采样时间旁。
        del probe["inference_speed"]
        refresh("qwen-speed")
        expect(speed).to_contain_text("暂无数据")
        expect(speed.locator("strong")).to_have_count(0)
        self.assertEqual(errors, [])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
