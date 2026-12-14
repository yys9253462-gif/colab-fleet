"""实际操作图像/视频面板，核对请求、响应节点与隔离账本内保存的试验场历史。"""

import base64
import re
import sys
import unittest
from pathlib import Path

from playwright.sync_api import TimeoutError as BrowserTimeout

from browser_simulation import login, simulation


GATE_MEDIA = r"""
() => {
  window.mediaReplies = [];
  for (const method of ['text','blob']) {
    const native = Response.prototype[method];
    Response.prototype[method] = async function() {
      const value = await native.call(this);
      // modelFetch 包装响应流后不保留 URL，按模拟生成路由的专用标记暂停文本和二进制回执。
      if (this.headers.get('X-Test-Reply') === 'visual') {
        await new Promise(resolve => {
          mediaReplies.push(resolve);
          document.documentElement.dataset.mediaReplies = String(mediaReplies.length);
        });
      }
      return value;
    };
  }
}
"""


class VisualArchiveTest(unittest.TestCase):
    def test_archive_follows_request(self):
        samples = Path(__file__).resolve().parents[2] / "internal/domain/gateway/samples"
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for case in ("图像", "图像默认", "视频直出", "视频JSON", "视频步数", "视频排队", "取消图像", "取消视频"):
                        with self.subTest(width=width, case=case):
                            page = context.new_page()
                            try:
                                self.check(page, origin, api, headers, samples, width, case)
                            finally:
                                page.close()
                finally:
                    context.close()
        self.assertFalse(Path(data).exists(), "演练实例退出后仍有临时数据")

    def check(self, page, origin, api, headers, samples, width, case):
        page.set_default_timeout(5000)
        video = "视频" in case
        cancelled = case.startswith("取消")
        kind = "video" if video else "image"
        default = case == "图像默认"
        original, replacement = f"fixture/{kind}-a", f"fixture/{kind}-b"
        prompt = f"本地{case}{width}第一次"
        actual_node = None if case in ("图像默认", "视频JSON") else "receipt-node"
        requests, archive_calls, errors = [], [], []
        items = [dict(id=f"d-{i}", node_id=f"menu-node-{i}", model_name=name, status="running",
                      gateway_access={"protocol": "openai-" + kind}) for i, name in enumerate((original, replacement))]
        page.route("**/api/recipes/deployments*", lambda r: r.fulfill(json={"items": items, "total": len(items)}))
        page.add_init_script("sessionStorage.setItem('nexus_v2_playground_session_api_key','local-fixture-only')")
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)
        page.on("request", lambda r: archive_calls.append(r.post_data_json) if r.method == "POST"
                and r.url.endswith("/api/gateway/playground/tasks") else None)

        def respond(route):
            requests.append(route.request.post_data_json)
            response_headers = {"X-Nexus-Mode": "simulation", "X-Test-Reply": "visual"}
            if actual_node:
                response_headers["X-Nexus-Node-Id"] = actual_node
            if case == "视频排队":
                route.fulfill(json={"task_id": "local-queued", "status": "queued"}, headers=response_headers)
            elif video and case != "视频JSON":
                route.fulfill(body=(samples / "simulation.mp4").read_bytes(), content_type="video/mp4", headers=response_headers)
            else:
                media = (samples / ("simulation.mp4" if video else "simulation.png")).read_bytes()
                route.fulfill(json={"data": [{"b64_json": base64.b64encode(media).decode("ascii")}]}, headers=response_headers)

        page.route(origin + "/v1/" + ("videos" if video else "images") + "/generations", respond)
        page.goto(origin + f"/#/playground?tab={kind}&model={original}")
        page.evaluate(GATE_MEDIA)
        models = page.get_by_label("选择在线模型")
        models.wait_for()
        self.assertEqual(models.input_value(), original)
        entry = page.get_by_placeholder(re.compile("描述画面主体" if video else "描述您想绘制"))
        generate = page.get_by_role("button", name="立即生成短视频" if video else "立即生成图片", exact=True)

        def configure(next_values):
            if video:
                page.get_by_role("button", name=re.compile("^49 帧" if next_values else "^25 帧")).click()
                page.get_by_label("帧率").select_option("24" if next_values else "16")
                if case == "视频步数":
                    page.get_by_placeholder("模型最优", exact=True).fill("9" if next_values else "3")
                page.locator("label").filter(has=page.get_by_text("画幅", exact=True)).locator("select").select_option(
                    "832x480" if next_values else "960x544")
                params = dict(frames=49 if next_values else 25, fps=24 if next_values else 16,
                              resolution="832x480" if next_values else "960x544")
                if case == "视频步数":
                    params["steps"] = 9 if next_values else 3
                return params
            page.get_by_role("button", name=re.compile("^1024×1024" if next_values else "^512×512")).click()
            page.get_by_role("button", name="20步" if next_values else "4步", exact=True).click()
            page.get_by_label("生成张数").select_option("4" if next_values else "2")
            return dict(size="1024x1024" if next_values else "512x512", n=4 if next_values else 2, steps=20 if next_values else 4)

        def held(n):
            page.locator(f'html[data-media-replies="{n}"]').wait_for(state="attached", timeout=8000)

        def release(i):
            page.evaluate("""async i => {
              mediaReplies[i]();
              await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
            }""", i)

        original_params = {} if default else configure(False)
        entry.fill(prompt)
        generate.click()
        try:
            held(1)
        except BrowserTimeout:
            if case == "视频步数" and not requests and any("trim" in e for e in errors):
                self.fail("填写合法视频步数后发生 trim 错误，没有发出推理请求")
            raise
        models.select_option(replacement)
        edited_params = configure(True)
        entry.fill(prompt + "第二次")
        self.assertEqual(requests[0]["model"], original)
        self.assertEqual(requests[0]["prompt"], prompt)
        for k, v in original_params.items():
            self.assertEqual(requests[0][k], v)
        if cancelled:
            page.get_by_role("button", name="取消", exact=True).click()
            generate.click()
            held(2)
            release(0)
            self.assertEqual(len(archive_calls), 0, "取消后的旧回执仍产生成功归档")
            self.assertTrue(page.get_by_role("button", name="取消", exact=True).is_visible(), "旧回执解除了新请求的等待")
        if case == "视频排队":
            release(0)
            page.get_by_text("视频已进入异步渲染队列", exact=True).wait_for()
            self.assertEqual(archive_calls, [])
        else:
            with page.expect_response(lambda r: r.url.endswith("/api/gateway/playground/tasks") and r.request.method == "POST") as stored:
                release(1 if cancelled else 0)
            self.assertTrue(stored.value.ok)
            chosen_prompt = prompt + "第二次" if cancelled else prompt
            records = api.get("/api/gateway/playground/tasks?limit=200", headers=headers).json()["items"]
            if cancelled:
                self.assertFalse(any(row["prompt"] == prompt for row in records), "取消的旧任务已进入历史")
                self.assertEqual(requests[1]["model"], replacement)
                self.assertEqual(requests[1]["prompt"], chosen_prompt)
                for k, v in edited_params.items():
                    self.assertEqual(requests[1][k], v)
            record = next(row for row in records if row["prompt"] == chosen_prompt)
            expected_params = dict(edited_params if cancelled else original_params, mode="simulation")
            self.assertEqual((record["model"], record.get("node_id") or None, record["params"]),
                             (replacement if cancelled else original, actual_node, expected_params))
            self.assertEqual((record["task_type"], record["status"]), (kind, "succeeded"))
            self.assertIn("演练样片" if video else "演练样图", record["output_text"])
            self.assertLess(len(record["output_text"]), 180)
            self.assertTrue(set(archive_calls[0]) <= {"task_type", "model", "node_id", "prompt", "output_text", "params", "status"})
            self.assertEqual(len(archive_calls), 1)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
        self.assertFalse(errors, "浏览器出现意外错误")


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
