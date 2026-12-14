"""高危前端链路端到端浏览器回归（覆盖 E-01/E-02/E-03/E-04/E-05、VER-E03 与 VER-E09）。"""
import re
import sys
import unittest
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


class R29CriticalFlowsTest(unittest.TestCase):
    def test_ssh_pin_error_recovery_72h_card_and_force_reset(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            self.assertTrue(api.patch("/api/settings", headers=headers, data={"privacy_mask_default": False}).ok)
            pool = api.get("/api/pool/nodes", headers=headers).json()
            pool["items"] = [
                dict(
                    id="ssh-err-01",
                    name="机房异常自有主机",
                    note="原备注",
                    source_type="ssh",
                    status="error",
                    mode="live",
                    gpu_type="RTX 4090",
                    cu_per_hour=0,
                    vram_used_gb=12,
                    vram_total_gb=24,
                    disk_used_gb=80,
                    disk_total_gb=500,
                    ssh_host="203.0.113.40",
                    ssh_port=2222,
                    ssh_user="opsroot",
                    ssh_auth_type="password",
                    has_ssh_credential=True,
                    last_keep_alive_error="主机 203.0.113.40 密钥指纹不匹配",
                    created_at="2026-12-10T00:00:00Z",
                    updated_at="2026-12-14T00:00:00Z",
                ),
                dict(
                    id="colab-72h",
                    name="对账保留停机卡",
                    source_type="colab",
                    status="stopped",
                    verified_stopped=True,
                    account_missing=True,
                    can_clear_stopped_gpu=True,
                    mode="live",
                    gpu_type="L4-24GB",
                    cu_per_hour=4.82,
                    vram_used_gb=0,
                    vram_total_gb=24,
                    idle_seconds=0,
                    created_at="2026-12-12T00:00:00Z",
                    updated_at="2026-12-13T12:00:00Z",
                ),
                dict(
                    id="colab-run",
                    name="运行中训练卡",
                    source_type="colab",
                    status="running",
                    verified_stopped=False,
                    account_missing=False,
                    mode="live",
                    gpu_type="A100-80GB",
                    cu_per_hour=13.08,
                    vram_used_gb=48,
                    vram_total_gb=80,
                    idle_seconds=30,
                    keep_alive_enabled=True,
                    keep_alive_count=2,
                    created_at="2026-12-14T01:00:00Z",
                    updated_at="2026-12-14T01:00:00Z",
                ),
            ]
            deployments = dict(
                items=[
                    dict(
                        id="dep-ssh-1",
                        node_id="ssh-err-01",
                        node_name="机房异常自有主机",
                        model_name="Qwen3-32B-FP8",
                        recipe_name="Qwen3-32B",
                        status="running",
                        mode="live",
                        tuning_protocol="openai-chat",
                        created_at="2026-12-14T00:00:00Z",
                    )
                ],
                total=1,
                running_count=1,
                failed_count=0,
                stopped_count=0,
            )

            ctx = login(browser, 1440, origin, password)
            try:
                page = ctx.new_page()
                page.set_default_timeout(5000)
                errors = []
                page.on("pageerror", lambda exc: errors.append(str(exc)))
                page.on(
                    "console",
                    lambda msg: errors.append(msg.text)
                    if msg.type == "error" and "status of 409" not in msg.text
                    else None,
                )

                pin_state = {
                    "host": "203.0.113.40:2222",
                    "pinned": True,
                    "key_type": "ssh-ed25519",
                    "fingerprint": "SHA256:r29demoFingerprint0011223344",
                    "pinned_at": "2026-12-10T08:00:00Z",
                }
                patch_bodies = []
                pin_methods = []
                reset_bodies = []

                page.route(origin + "/api/pool/nodes", lambda route: route.fulfill(json=pool))
                page.route(
                    re.compile(re.escape(origin + "/api/recipes/deployments") + r"(?:\?.*)?$"),
                    lambda route: route.fulfill(json=deployments),
                )

                def handle_pin(route):
                    method = route.request.method
                    pin_methods.append(method)
                    if method == "DELETE":
                        pin_state["pinned"] = False
                        pin_state["key_type"] = ""
                        pin_state["fingerprint"] = ""
                        route.fulfill(json={"cleared": True, "host": pin_state["host"], "message": "已重置主机公钥指纹"})
                    else:
                        route.fulfill(json=pin_state)

                def handle_patch_node(route):
                    if route.request.method == "PATCH":
                        body = route.request.post_data_json
                        patch_bodies.append(body)
                        updated = dict(pool["items"][0], **body)
                        pool["items"][0] = updated
                        route.fulfill(json=updated)
                    else:
                        route.continue_()

                def handle_reset_node(route):
                    body = route.request.post_data_json
                    reset_bodies.append(body)
                    if not body.get("force"):
                        route.fulfill(
                            status=409,
                            json={"detail": "该显卡正在执行模型训练任务，请先停止训练或显式传入 force=true 确认强制重置"},
                        )
                    else:
                        route.fulfill(json={"message": "显卡已强制重置", "vram_used_gb": 0.2, "vram_total_gb": 80})

                page.route(origin + "/api/pool/nodes/ssh-err-01/ssh-host-pin", handle_pin)
                page.route(origin + "/api/pool/nodes/ssh-err-01", handle_patch_node)
                page.route(origin + "/api/recipes/nodes/colab-run/reset", handle_reset_node)

                page.goto(origin + "/#/gpu-pool")
                ssh_card = page.locator("article.gpu-node").filter(has=page.get_by_text("机房异常自有主机", exact=True))
                expect(ssh_card).to_be_visible()

                # E-04：挂着在线模型的 error 自有主机必须同时显示异常横幅与当前模型区
                expect(ssh_card.locator(".node-warning").first).to_be_visible()
                expect(ssh_card.get_by_text("Qwen3-32B-FP8", exact=True)).to_be_visible()

                # E-01：error 自有主机必须开放探活自检、重新启用 / 恢复、连接与指纹三个入口
                expect(ssh_card.get_by_role("button", name="探活自检", exact=True)).to_be_visible()
                expect(ssh_card.get_by_role("button", name="重新启用 / 恢复", exact=True)).to_be_visible()
                pin_btn = ssh_card.get_by_role("button", name="连接与指纹", exact=True)
                expect(pin_btn).to_be_visible()

                # E-05：72 小时已确认停机留痕卡保持中性已停止态与普通移除，不标红警、不强迫走强制移除
                stopped_card = page.locator("article.gpu-node").filter(has=page.get_by_text("对账保留停机卡", exact=True))
                expect(stopped_card).to_be_visible()
                expect(stopped_card.get_by_text("已停止", exact=True)).to_be_visible()
                expect(stopped_card.get_by_text(re.compile("72 小时对账保留"))).to_be_visible()
                expect(stopped_card.get_by_text("原账号已删除（已确认停机）", exact=True)).to_be_visible()
                expect(stopped_card.get_by_role("button", name="移除", exact=True)).to_be_visible()
                expect(stopped_card.get_by_role("button", name="强制移除", exact=True)).to_have_count(0)
                expect(stopped_card.locator(".node-warning")).to_have_count(0)

                # E-01：打开编辑与指纹弹窗 -> 核验 GET 指纹 -> 重置指纹 DELETE -> 留空凭据改名保存 PATCH 不带 ssh_credential
                pin_btn.click()
                dlg = page.get_by_role("dialog").first
                expect(dlg.get_by_text("ssh-ed25519", exact=True)).to_be_visible()
                expect(dlg.get_by_text("SHA256:r29demoFingerprint0011223344", exact=True)).to_be_visible()

                dlg.get_by_role("button", name="重置主机指纹", exact=True).click()
                confirm_dlg = page.get_by_role("dialog").filter(has=page.get_by_text("确认重置主机公钥指纹", exact=True))
                expect(confirm_dlg).to_be_visible()
                confirm_btn = confirm_dlg.get_by_role("button", name="确认重置指纹", exact=True)
                expect(confirm_btn).to_be_disabled()
                confirm_dlg.locator('input[type="checkbox"]').check()
                expect(confirm_btn).to_be_enabled()
                confirm_btn.click()
                expect(dlg.get_by_text(re.compile("尚未钉扎历史公钥指纹"))).to_be_visible()
                self.assertEqual(pin_methods, ["GET", "DELETE", "GET"])

                dlg.locator("#gpu-label").fill("机房异常自有主机-已修复")
                dlg.get_by_role("button", name="保存更改", exact=True).click()
                expect(page.get_by_text("机房异常自有主机-已修复", exact=True)).to_be_visible()
                self.assertEqual(len(patch_bodies), 1)
                self.assertEqual(patch_bodies[0]["name"], "机房异常自有主机-已修复")
                self.assertNotIn("ssh_credential", patch_bodies[0], "留空凭据保存不得向后端发送 ssh_credential 覆写")

                # VER-E09：NodeResetModal 首次提交不带 force -> 409 训练冲突拦截 -> 勾选强制确认后提交 force=true
                run_card = page.locator("article.gpu-node").filter(has=page.get_by_text("运行中训练卡", exact=True))
                run_card.get_by_role("button", name="重置显卡", exact=True).click()
                reset_dlg = page.get_by_role("dialog").filter(has=page.get_by_text("一键重置显卡", exact=True))
                expect(reset_dlg).to_be_visible()
                reset_dlg.get_by_role("button", name="确认重置", exact=True).click()

                expect(reset_dlg.get_by_text("检测到进行中的模型训练任务，已拦截常规重置", exact=True)).to_be_visible()
                force_btn = reset_dlg.get_by_role("button", name="强制终止训练并重置", exact=True)
                expect(force_btn).to_be_disabled()
                reset_dlg.get_by_text("强制终止训练并重置显卡", exact=True).click()
                expect(force_btn).to_be_enabled()
                force_btn.click()
                expect(reset_dlg).to_have_count(0)
                self.assertEqual(len(reset_bodies), 2)
                self.assertNotIn("force", reset_bodies[0])
                self.assertTrue(reset_bodies[1].get("force"))
                self.assertEqual(errors, [])
            finally:
                ctx.close()
        self.assertFalse(Path(data).exists())

    def test_multi_page_privacy_mask_and_racer_dirty_region_guard(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            self.assertTrue(api.patch("/api/settings", headers=headers, data={"privacy_mask_default": True}).ok)
            self.assertTrue(
                api.post(
                    "/api/accounts",
                    headers=headers,
                    data={"alias": "绝密主力号", "email": "topsecret@example.invalid", "role": "compute", "cu_balance": 100},
                ).ok
            )

            ctx = login(browser, 1440, origin, password)
            try:
                page = ctx.new_page()
                page.set_default_timeout(5000)
                errors = []
                page.on("pageerror", lambda exc: errors.append(str(exc)))
                page.on(
                    "console",
                    lambda msg: errors.append(msg.text)
                    if msg.type == "error" and "status of 409" not in msg.text
                    else None,
                )

                # 预先注册显卡池与代理拦截，避免顶栏壳层先拉取空缓存导致切页命中旧空列表
                pool_mock = {
                    "items": [
                        dict(
                            id="ssh-priv",
                            name="核心私有主机",
                            source_type="ssh",
                            status="running",
                            mode="simulation",
                            gpu_type="RTX 4090",
                            cu_per_hour=0,
                            vram_used_gb=4,
                            vram_total_gb=24,
                            disk_used_gb=50,
                            disk_total_gb=500,
                            ssh_host="198.51.100.99",
                            ssh_port=2202,
                            ssh_user="hiddenadmin",
                            created_at="2026-12-14T00:00:00Z",
                        )
                    ],
                    "stats": {"total_nodes": 1, "running_nodes": 1, "warm_nodes": 0, "stopped_nodes": 0},
                }
                page.route(origin + "/api/pool/nodes", lambda route: route.fulfill(json=pool_mock))

                # 1. 代理页：验证订阅名在隐私模式下仅单次打码，绝不出现明文或二次打码（VER-E03）
                overview = {
                    "total_subscriptions": 2,
                    "enabled_subscriptions": 2,
                    "total_nodes": 2,
                    "enabled_nodes": 2,
                    "healthy_nodes": 2,
                    "regions": [
                        dict(region_code="JP", region_label="日本", total_nodes=2, enabled_nodes=2, healthy_nodes=2,
                             colab_recommended=True, best_latency_ms=35),
                        dict(region_code="SG", region_label="新加坡", total_nodes=1, enabled_nodes=0, healthy_nodes=0,
                             colab_recommended=False, best_latency_ms=None),
                    ],
                    "subscriptions": [
                        dict(id="sub-1", name="日本线", source_type="url", url_masked="https://sub.example.invalid/jp",
                             enabled=True, node_count=1, healthy_node_count=1, region_count=1, created_at="", updated_at=""),
                        dict(id="sub-2", name="东京高速专线", source_type="url", url_masked="https://sub.example.invalid/tyo",
                             enabled=True, node_count=1, healthy_node_count=1, region_count=1, created_at="", updated_at=""),
                    ],
                    "nodes": [
                        dict(id="pn-1", subscription_id="sub-1", name="专线节点一", protocol="hysteria2",
                             region_code="JP", region_label="日本", server_masked="jp1.example.invalid",
                             port=443, enabled=True, last_test_ok=True, latency_ms=35),
                        dict(id="pn-2", subscription_id="sub-2", name="专线节点二", protocol="vless",
                             region_code="JP", region_label="日本", server_masked="jp2.example.invalid",
                             port=443, enabled=True, last_test_ok=True, latency_ms=48),
                    ],
                }
                page.route(origin + "/api/proxies/overview", lambda route: route.fulfill(json=overview))
                page.goto(origin + "/#/proxies")
                table_text = page.locator(".node-table").inner_text()
                self.assertNotIn("日本线", table_text)
                self.assertNotIn("东京高速专线", table_text)
                self.assertNotIn("日******", table_text, "代理表订阅名发生双重打码回归")
                self.assertIn("日****", table_text)
                self.assertIn("东京****线", table_text)

                # 2. 显卡池页：验证自有主机 ssh_user 与 ssh_host 在隐私模式下不泄露（E-02）
                page.goto(origin + "/#/gpu-pool")
                pool_main = page.get_by_role("main")
                expect(pool_main.get_by_text(re.compile(r"\*\*\*@"))).to_be_visible()
                pool_text = pool_main.inner_text()
                self.assertNotIn("hiddenadmin", pool_text)
                self.assertNotIn("198.51.100.99", pool_text)
                self.assertNotIn("核心私有主机", pool_text)

                # 3. 抢卡页（独立新页签避免复用代理页缓存）：验证日志终端脱敏（E-02）以及路由注入脏地区后关直连被拦截（E-03）
                racer_page = ctx.new_page()
                racer_page.set_default_timeout(5000)
                racer_page.on("pageerror", lambda exc: errors.append(str(exc)))
                racer_page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
                racer_tasks = {
                    "items": [
                        dict(
                            id="task-priv-1",
                            name="账号「绝密主力号」多区抢卡",
                            status="won",
                            mode="simulation",
                            gpu_priority=["A100-40GB"],
                            created_at="2026-12-14T00:00:00Z",
                            finished_at="2026-12-14T00:00:15Z",
                            logs=[
                                dict(
                                    task_id="task-priv-1",
                                    seq=1,
                                    type="gpu_receipt",
                                    region="JP",
                                    timestamp="2026-12-14T00:00:10Z",
                                    message="绝密主力号·CLI 命中 A100，端点 m-s-secret7788，邮箱 topsecret@example.invalid",
                                )
                            ],
                        )
                    ],
                    "won_count": 1,
                    "running_count": 0,
                }
                racer_page.route(
                    re.compile(re.escape(origin + "/api/racer/tasks") + r"(?:\?.*)?$"),
                    lambda route: route.fulfill(json=racer_tasks),
                )
                no_enabled_overview = dict(
                    overview,
                    regions=[dict(region_code="SG", region_label="新加坡", total_nodes=1, enabled_nodes=0, healthy_nodes=0, colab_recommended=False)],
                )
                racer_page.route(origin + "/api/proxies/overview", lambda route: route.fulfill(json=no_enabled_overview))
                racer_page.goto(origin + "/#/racer?region=SG,DEAD_ZONE")

                terminal = racer_page.locator(".racer-terminal")
                expect(terminal).to_be_visible()
                expect(terminal.get_by_text(re.compile("命中 A100"))).to_be_visible()
                term_text = terminal.inner_text()
                self.assertNotIn("绝密主力号", term_text)
                self.assertNotIn("m-s-secret7788", term_text)
                self.assertNotIn("topsecret@example.invalid", term_text)

                # 取消勾选「并发富余时保留本机直连」，在无可用代理地区下必须弹出拦截提示并禁用启动按钮
                direct_checkbox = racer_page.get_by_role("checkbox", name=re.compile("本机直连"))
                expect(direct_checkbox).to_be_visible()
                if direct_checkbox.is_checked():
                    direct_checkbox.uncheck()
                expect(racer_page.get_by_text(re.compile("没有已启用的可用地区|请选择至少一个可用代理地区"))).to_be_visible()
                start_btn = racer_page.get_by_role("button", name=re.compile("启动.*抢卡|开始.*抢卡")).first
                expect(start_btn).to_be_disabled()
                self.assertEqual(errors, [])
            finally:
                ctx.close()
        self.assertFalse(Path(data).exists())


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
