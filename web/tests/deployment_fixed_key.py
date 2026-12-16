"""本机演练两张卡上的固定密钥、跨卡重签、停服与重新部署。"""
import re
import sqlite3
import sys
import unittest
from contextlib import closing, contextmanager
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation
from recipe_deploy_target import ALPHA, BETA, RECIPE, open_kokoro, seed_nodes


@contextmanager
def session(width):
    with simulation(BINARY) as (origin, password, browser, api, headers, data):
        with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
            seed_nodes(db)
        context = login(browser, width, origin, password)
        try:
            page = context.new_page()
            page.set_default_timeout(5000)
            page.add_init_script(f"""
                localStorage.setItem("nexus_v2_privacy", "{int(width == 390)}");
                localStorage.setItem("nexus_v2_theme", "{'dark' if width == 390 else 'light'}");
                Object.defineProperty(navigator, "clipboard", {{value: {{
                    writeText: async text => {{window.clip = text;}}
                }}}});
            """)
            errors = []
            page.on("pageerror", lambda err: errors.append(type(err).__name__))
            yield page, origin, api, headers
            assert not errors, errors
            assert page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1")
        finally:
            context.close()


def switch(container):
    return container.get_by_role("switch", name="固定密钥", exact=True)


def copy_key(card):
    card.page.evaluate("window.clip = null")
    card.get_by_role("button", name="复制专属接口密钥", exact=True).click()
    return card.page.evaluate("window.clip")


class DeploymentFixedKeyTest(unittest.TestCase):
    def test_rotation_notice_retains_mode(self):
        with session(1440) as (page, origin, api, headers):
            dep = api.post("/api/recipes/deploy", headers=headers,
                           data={"node_id": ALPHA, "recipe_id": RECIPE, "fixed_model_key": True}).json()
            self.assertTrue(api.put("/api/recipes/deployments/" + dep["id"] + "/fixed-key",
                                    headers=headers, data={"enabled": False}).ok)
            page.goto(origin + "/#/playground")
            page.get_by_title("打开网关密钥管理、状态码分布与调用流水抽屉").click()
            page.get_by_title("原地轮换新密钥（旧密钥立即失效）").click()
            dialog = page.get_by_role("dialog", name="确认原地轮换网关密钥")
            expect(dialog).to_contain_text("保留原运行模式", timeout=2000)
            with page.expect_response(lambda r: "/rotate?" in r.url) as rotated:
                dialog.get_by_role("button", name="确认轮换", exact=True).click()
            self.assertTrue(rotated.value.ok)
            self.assertEqual(rotated.value.json()["key"]["fixed_mode"], dep["mode"])

    def test_offline_fixed_key_can_be_unpinned_from_gateway(self):
        for width in (1440, 390):
            with self.subTest(width=width), session(width) as (page, origin, api, headers):
                dep = api.post("/api/recipes/deploy", headers=headers,
                               data={"node_id": ALPHA, "recipe_id": RECIPE, "fixed_model_key": True}).json()
                access = dep["gateway_access"]
                url = "/api/gateway/keys/" + access["api_key_id"]
                self.assertTrue(api.post("/api/recipes/deployments/" + dep["id"] + "/stop", headers=headers, data={}).ok)
                page.goto(origin + "/#/playground")
                page.get_by_title("打开网关密钥管理、状态码分布与调用流水抽屉").click()
                drawer = page.locator(".gateway-access")
                action = drawer.get_by_role("button", name="解除固定并停用", exact=True)
                expect(action).to_be_visible(timeout=3000)
                expect(drawer).to_contain_text("固定于 " + dep["model_name"] + "，当前无部署")
                action.click()
                confirm = page.get_by_role("dialog", name="确认解除固定并停用")
                expect(confirm).to_contain_text("保留")
                with page.expect_response(lambda r: r.request.method == "PATCH" and urlsplit(r.url).path == url) as response:
                    confirm.get_by_role("button", name="确认解除并停用").click()
                self.assertEqual(response.value.status, 200)
                self.assertTrue(parse_qs(urlsplit(response.value.url).query) == {
                    "expected_binding": ["fixed"], "expected_key_version": [access["key_version"]]})
                expect(action).to_have_count(0)
                entry = next(k for k in api.get("/api/gateway/keys",headers=headers).json()["items"] if k["id"]==access["api_key_id"])
                self.assertFalse(entry.get("enabled") or entry.get("fixed_model") or entry.get("raw_key"))
                self.assertEqual(api.get("/v1/models",headers={"Authorization":"Bearer "+access["api_key"]}).status,401)

    def test_offline_wizard_guidance(self):
        with session(1440) as (page, origin, api, headers):
            dep = api.post("/api/recipes/deploy", headers=headers,
                           data={"node_id": ALPHA, "recipe_id": RECIPE, "fixed_model_key": True}).json()
            self.assertTrue(api.post("/api/recipes/deployments/" + dep["id"] + "/stop", headers=headers, data={}).ok)
            page.goto(origin + "/#/recipes")
            open_kokoro(page)
            dialog = page.get_by_role("dialog")
            expect(switch(dialog)).to_have_attribute("aria-checked","true")
            expect(dialog).to_contain_text("解除固定并停用",timeout=2000)
            expect(dialog).to_contain_text("网关试验场")

    def test_expired_fixed_key_is_visible_to_admin(self):
        with session(1440) as (page, origin, api, headers):
            dep = api.post("/api/recipes/deploy",headers=headers,
                           data={"node_id": ALPHA,"recipe_id": RECIPE,"fixed_model_key": True}).json()
            access=dep["gateway_access"]
            self.assertTrue(api.patch("/api/gateway/keys/"+access["api_key_id"],headers=headers,
                                      data={"expires_at":"2001-01-01T01:00:00Z"}).ok)
            page.goto(origin+"/#/playground")
            page.get_by_title("打开网关密钥管理、状态码分布与调用流水抽屉").click()
            row=page.locator(".gateway-access tr").filter(has_text=dep["model_name"])
            expect(row).to_contain_text("已过期")
            self.assertTrue(access["api_key"] in row.inner_text(),"管理员应可查看已过期但启用的密钥")
            expect(row.get_by_role("button", name="解除固定并停用")).to_have_count(0)

    def test_playground_discards_disabled_launch_key(self):
        with session(1440) as (page, origin, api, headers):
            dep = api.post("/api/recipes/deploy", headers=headers,
                           data={"node_id": ALPHA, "recipe_id": RECIPE, "params": {}, "fixed_model_key": True}).json()
            access = dep["gateway_access"]
            page.goto(origin + "/#/deployments")
            page.locator("article.deployment").get_by_role("button", name="立即试听配音").click()
            chip = page.locator(".key-status.active")
            expect(chip).to_be_visible()
            self.assertTrue(access["api_key"] in chip.inner_html())
            disabled = api.patch("/api/gateway/keys/" + access["api_key_id"], headers=headers, data={"enabled": False})
            self.assertTrue(disabled.ok)
            with page.expect_response(lambda r: r.url.startswith(origin + "/api/recipes/deployments?")) as refreshed:
                page.get_by_title("刷新在线模型与归档").click()
            self.assertFalse(refreshed.value.json()["items"][0]["gateway_access"].get("api_key"))
            page.evaluate("() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))")
            self.assertFalse(chip.count(), "已停用的固定密钥仍从部署跳转草稿恢复")
            self.assertFalse(access["api_key"] in page.locator("body").inner_html())

    def test_gateway_refresh_retires_obsolete_issued_and_editing_key(self):
        with session(1440) as (page, origin, api, headers):
            dep = api.post("/api/recipes/deploy", headers=headers,
                           data={"node_id": ALPHA, "recipe_id": RECIPE, "params": {}, "fixed_model_key": True}).json()
            page.goto(origin + "/#/playground")
            page.get_by_title("打开网关密钥管理、状态码分布与调用流水抽屉").click()
            page.get_by_title("原地轮换新密钥（旧密钥立即失效）").click()
            with page.expect_response(lambda r: "/rotate?" in r.url) as rotation:
                page.get_by_role("button", name="确认轮换", exact=True).click()
            self.assertTrue(rotation.value.ok)
            self.assertEqual(parse_qs(urlsplit(rotation.value.url).query), {
                "expected_binding": ["fixed"], "expected_key_version": [dep["gateway_access"]["key_version"]]})
            issued = rotation.value.json()["raw_key"]
            latest = page.get_by_role("button", name="复制新签网关密钥", exact=True)
            expect(latest).to_be_visible()
            page.get_by_title("在线编辑备注、限速、有效期、作用域与模型白名单").click()
            rotated = api.post("/api/recipes/deployments/" + dep["id"] + "/rotate-key",
                               headers=headers, data={"revoke_previous": True})
            self.assertTrue(rotated.ok)
            current = rotated.json()["gateway_access"]["api_key"]
            with page.expect_response(origin + "/api/gateway/keys"):
                page.get_by_title("刷新密钥列表与近 24 小时调用统计").click()
            page.evaluate("() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))")
            dialog = page.get_by_role("dialog")
            self.assertTrue(current in dialog.inner_html(), "网关列表未更新")
            self.assertFalse(issued in dialog.inner_html(), "新签结果或编辑中的策略仍在显示失效密钥")
            self.assertFalse(latest.count(), "网关抽屉仍提供已被跨页轮换的旧密钥")

    def test_other_tab_rotated_shared_key_requires_new_confirmation(self):
        with session(1440) as (page, origin, api, headers):
            dep = api.post("/api/recipes/deploy", headers=headers,
                           data={"node_id": ALPHA, "recipe_id": RECIPE, "params": {}, "fixed_model_key": True}).json()
            base = "/api/recipes/deployments/" + dep["id"]
            page.goto(origin + "/#/deployments")
            card = page.locator("article.deployment")
            expect(switch(card)).to_have_attribute("aria-checked", "true")
            card.get_by_role("button", name="重签", exact=True).click()
            dialog = page.get_by_role("dialog")
            expect(dialog).to_be_visible()
            rotated = api.post(base + "/rotate-key", headers=headers, data={"revoke_previous": True})
            self.assertTrue(rotated.ok)
            access = rotated.json()["gateway_access"]
            self.assertTrue(access["key_version"] != dep["gateway_access"]["key_version"])
            with page.expect_response(lambda r: r.url.startswith(origin + base + "/rotate-key?")) as stale:
                dialog.get_by_role("button", name="确认重签新密钥", exact=True).click()
            self.assertEqual(stale.value.status, 409)
            expect(dialog).to_have_count(0)
            self.assertTrue(copy_key(card) == access["api_key"])
            changed = api.post(base + "/rotate-key", headers=headers, data={"revoke_previous": True})
            self.assertTrue(changed.ok)
            with page.expect_response(lambda r: r.url.startswith(origin + "/api/recipes/deployments?") and r.ok):
                page.evaluate("window.dispatchEvent(new Event('visibilitychange'))")
            page.evaluate("() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))")
            self.assertTrue(copy_key(card) == changed.json()["gateway_access"]["api_key"],
                            "刚切回标签页时仍会复制旧密钥")

    def test_gateway_rotation_does_not_wait_for_list_to_replace_old_key(self):
        with session(1440) as (page, origin, api, headers):
            dep = api.post("/api/recipes/deploy", headers=headers,
                           data={"node_id": ALPHA, "recipe_id": RECIPE, "params": {}, "fixed_model_key": True}).json()
            page.goto(origin + "/#/playground")
            page.get_by_title("打开网关密钥管理、状态码分布与调用流水抽屉").click()
            page.get_by_title("原地轮换新密钥（旧密钥立即失效）").click()
            # 列表刷新故障不能让旧值和已签发的新密钥同时可复制。
            page.route(origin + "/api/gateway/keys", lambda route: route.fulfill(status=503, json={"detail": "模拟列表超时"}))
            with page.expect_response(lambda r: "/rotate?" in r.url) as rotation:
                page.get_by_role("button", name="确认轮换", exact=True).click()
            self.assertTrue(rotation.value.ok)
            latest = page.get_by_role("button", name="复制新签网关密钥", exact=True)
            expect(latest).to_be_visible()
            dialog = page.get_by_role("dialog").filter(has=latest)
            self.assertFalse(dep["gateway_access"]["api_key"] in dialog.inner_html(), "轮换成功后列表仍残留旧密钥")
            dialog.get_by_role("button", name="复制网关接口密钥", exact=True).click()
            self.assertTrue(page.evaluate("window.clip") == rotation.value.json()["raw_key"])

    def test_disabled_binding_gives_recovery_path_before_redeploy(self):
        with session(390) as (page, origin, api, headers):
            dep = api.post("/api/recipes/deploy", headers=headers,
                           data={"node_id": ALPHA, "recipe_id": RECIPE, "params": {}, "fixed_model_key": True}).json()
            access = dep["gateway_access"]
            disabled = api.patch("/api/gateway/keys/" + access["api_key_id"], headers=headers, data={"enabled": False})
            self.assertTrue(disabled.ok)
            page.goto(origin + "/#/deployments")
            card = page.locator("article.deployment")
            expect(card).to_contain_text("密钥已停用")
            expect(card.get_by_role("button", name="复制专属接口密钥")).to_have_count(0)
            self.assertFalse(access["api_key"] in card.inner_html())
            page.goto(origin + "/#/recipes")
            open_kokoro(page)
            dialog = page.get_by_role("dialog")
            dialog.get_by_label(re.compile("目标算力节点|目标显卡")).select_option(BETA)
            expect(dialog).to_contain_text("密钥已停用")
            submit = dialog.get_by_role("button", name="确认一键部署", exact=True)
            expect(submit).to_be_disabled()
            enabled = api.patch("/api/gateway/keys/" + access["api_key_id"], headers=headers, data={"enabled": True})
            self.assertTrue(enabled.ok)
            dialog.get_by_role("button", name="重新查询").click()
            expect(submit).to_be_enabled()
            expect(switch(dialog)).to_have_attribute("aria-checked", "true")

    def test_wizard_blocks_pending_and_failed_binding_lookup(self):
        with session(1440) as (page, origin, _api, _headers):
            pending = []
            lookup = origin + "/api/recipes/fixed-key?*"
            page.route(lookup, lambda route: pending.append(route))
            page.goto(origin + "/#/recipes")
            open_kokoro(page)
            dialog = page.get_by_role("dialog")
            submit = dialog.get_by_role("button", name="确认一键部署", exact=True)
            expect(dialog.get_by_text("正在查询固定密钥设置…", exact=True)).to_be_visible()
            was_disabled = submit.is_disabled()
            pending.pop().fulfill(status=503, json={"detail": "模拟查询失败"})
            self.assertTrue(was_disabled, "密钥设置未返回时仍可直接部署")
            retry = dialog.get_by_role("button", name="重新查询")
            expect(retry).to_be_visible()
            expect(submit).to_be_disabled()
            page.unroute(lookup)
            retry.click()
            expect(submit).to_be_enabled()

    def test_wizard_rechecks_after_stale_confirmation(self):
        with session(1440) as (page, origin, api, headers):
            dep = api.post("/api/recipes/deploy", headers=headers,
                           data={"node_id": ALPHA, "recipe_id": RECIPE, "params": {}}).json()
            page.goto(origin + "/#/recipes")
            open_kokoro(page)
            dialog = page.get_by_role("dialog")
            dialog.get_by_label(re.compile("目标算力节点|目标显卡")).select_option(BETA)
            expect(switch(dialog)).to_be_enabled()
            enabled = api.put("/api/recipes/deployments/" + dep["id"] + "/fixed-key",
                              headers=headers, data={"enabled": True})
            self.assertTrue(enabled.ok)
            with page.expect_response(origin + "/api/recipes/deploy") as attempt:
                dialog.get_by_role("button", name="确认一键部署", exact=True).click()
            self.assertEqual(attempt.value.request.post_data_json.get("expected_binding"), "independent")
            self.assertEqual(attempt.value.status, 409)
            expect(switch(dialog)).to_have_attribute("aria-checked", "true")
            expect(switch(dialog)).to_be_disabled()

    def test_stale_confirmation_refreshes_instead_of_changing_other_cards(self):
        with session(1440) as (page, origin, api, headers):
            deployed = api.post("/api/recipes/deploy", headers=headers,
                                data={"node_id": ALPHA, "recipe_id": RECIPE, "params": {}})
            self.assertTrue(deployed.ok)
            dep = deployed.json()
            endpoint = origin + "/api/recipes/deployments/" + dep["id"]
            page.goto(origin + "/#/deployments")
            card = page.locator("article.deployment")
            dialog = page.get_by_role("dialog")
            expect(switch(card)).to_have_attribute("aria-checked", "false")
            for action, button, before in [("rotate-key", "确认重签新密钥", "independent"),
                                            ("fixed-key", "确认关闭固定密钥", "fixed")]:
                if action == "rotate-key":
                    card.get_by_role("button", name="重签", exact=True).click()
                else:
                    switch(card).click()
                expect(dialog).to_be_visible()
                enabled = before == "independent"
                external = api.put(endpoint + "/fixed-key", headers=headers, data={"enabled": enabled})
                self.assertTrue(external.ok, external.status)
                with page.expect_response(lambda r: r.url.startswith(endpoint + "/" + action)) as attempt:
                    dialog.get_by_role("button", name=button, exact=True).click()
                self.assertEqual(parse_qs(urlsplit(attempt.value.url).query),
                                 {"expected_binding": [before], "expected_key_version": [dep["gateway_access"]["key_version"]]})
                self.assertEqual(attempt.value.status, 409)
                expect(dialog).to_have_count(0)
                expect(page.get_by_text("请核对最新密钥设置后重新确认", exact=True).first).to_be_visible()
                expect(switch(card)).to_have_attribute("aria-checked", str(enabled).lower())
            self.assertTrue(copy_key(card) == dep["gateway_access"]["api_key"])

    def test_deploy_receipt_refreshes_after_rotation(self):
        with session(1440) as (page, origin, api, headers):
            page.goto(origin + "/#/recipes")
            open_kokoro(page)
            dialog = page.get_by_role("dialog")
            switch(dialog).click()
            dialog.get_by_role("checkbox", name=re.compile("我确认共用密钥")).check()
            with page.expect_response(origin + "/api/recipes/deploy") as posted:
                dialog.get_by_role("button", name="确认一键部署", exact=True).click()
            receipt = posted.value.json()
            copy = dialog.get_by_role("button", name="复制专属接口密钥", exact=True)
            expect(copy).to_be_visible()
            rotated = api.post("/api/recipes/deployments/" + receipt["id"] + "/rotate-key",
                               headers=headers, data={"revoke_previous": True})
            self.assertTrue(rotated.ok)
            key = rotated.json()["gateway_access"]["api_key"]
            page.clock.install()
            page.clock.fast_forward(65_000)
            with page.expect_response(lambda r: r.url.startswith(origin + "/api/recipes/deployments?") and r.ok):
                page.evaluate("window.dispatchEvent(new Event('visibilitychange'))")
            page.evaluate("() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))")
            copy.click()
            self.assertTrue(page.evaluate("window.clip") == key, "部署结果弹窗仍然复制旧密钥")
            dialog.get_by_role("button", name="复制终端调用命令", exact=True).click()
            self.assertTrue(key in page.evaluate("window.clip"))
            self.assertFalse(receipt["gateway_access"]["api_key"] in dialog.inner_html())

    def test_model_change_drops_confirmation_and_rechecks(self):
        with session(390) as (page, origin, api, headers):
            first = api.post("/api/recipes/deploy", headers=headers,
                             data={"node_id": ALPHA, "recipe_id": RECIPE, "params": {}})
            self.assertTrue(first.ok, first.status)
            page.goto(origin + "/#/recipes")
            open_kokoro(page)
            dialog = page.get_by_role("dialog")
            dialog.get_by_label(re.compile("目标算力节点|目标显卡")).select_option(BETA)
            submit = dialog.get_by_role("button", name="确认一键部署", exact=True)
            switch(dialog).click()
            expect(submit).to_be_disabled()
            confirm = dialog.get_by_role("checkbox", name=re.compile("我确认共用密钥"))
            confirm.check()
            expect(submit).to_be_enabled()
            dialog.get_by_role("button", name=re.compile("^高级运行参数")).click()
            repo = dialog.get_by_label("开源模型仓库标识")
            lookup = origin + "/api/recipes/fixed-key?"
            with page.expect_response(lambda r: r.url.startswith(lookup)) as result:
                repo.fill("   demo/Other+Model   ")
            self.assertEqual(parse_qs(urlsplit(result.value.url).query), {"model_name": ["demo/Other+Model"]})
            expect(switch(dialog)).to_have_attribute("aria-checked", "false")
            expect(confirm).to_have_count(0)
            with page.expect_response(lambda r: r.url.startswith(lookup)):
                repo.fill(first.json()["model_name"])
            switch(dialog).click()
            expect(confirm).not_to_be_checked()
            confirm.check()
            with page.expect_response(origin + "/api/recipes/deploy") as posted:
                submit.click()
            self.assertTrue(posted.value.ok, posted.value.status)
            self.assertTrue(posted.value.json()["gateway_access"]["api_key"] == first.json()["gateway_access"]["api_key"])

    def test_share_rotate_and_split(self):
        for width in (1440, 390):
            with self.subTest(width=width), session(width) as (page, origin, api, headers):
                for node in (ALPHA, BETA):
                    result = api.post("/api/recipes/deploy", headers=headers,
                                      data={"node_id": node, "recipe_id": RECIPE, "params": {}})
                    self.assertTrue(result.ok, result.status)
                page.goto(origin + "/#/deployments")
                cards = page.locator("article.deployment")
                expect(cards).to_have_count(2)
                first, second = cards.first, cards.last
                dialog = page.get_by_role("dialog")
                expect(switch(first)).to_have_attribute("aria-checked", "false")
                key, other = copy_key(first), copy_key(second)
                self.assertTrue(key and other and key != other)
                second.get_by_role("button", name="客户端接入指南", exact=True).click()
                switch(first).click()
                expect(dialog).to_contain_text("失效")
                dialog.get_by_role("button", name="取消", exact=True).click()
                expect(switch(second)).to_have_attribute("aria-checked", "false")
                switch(first).click()
                dialog.get_by_role("button", name="确认开启固定密钥").click()
                expect(switch(second)).to_have_attribute("aria-checked", "true")
                self.assertTrue(copy_key(first) == copy_key(second) == key)
                second.get_by_role("button", name="重签", exact=True).click()
                expect(dialog).to_contain_text("所有显卡")
                dialog.get_by_role("button", name="确认重签新密钥").click()
                expect(dialog).to_have_count(0)
                new_key = copy_key(first)
                self.assertTrue(new_key and new_key not in (key, other) and copy_key(second) == new_key)
                second.get_by_role("button", name="复制终端调用命令", exact=True).click()
                snippet = page.evaluate("window.clip")
                self.assertTrue(new_key in snippet and key not in snippet and other not in snippet)
                if width == 390:
                    self.assertFalse(any(k in page.locator("body").inner_html() for k in (key, other, new_key)))
                switch(first).click()
                expect(dialog).to_contain_text("独立")
                dialog.get_by_role("button", name="确认关闭固定密钥").click()
                expect(switch(second)).to_have_attribute("aria-checked", "false")
                self.assertTrue(copy_key(first) == new_key and copy_key(second) not in (None, new_key, key, other))

    def test_first_deploy_and_reuse_after_stop(self):
        for width in (1440, 390):
            with self.subTest(width=width), session(width) as (page, origin, api, headers):
                dialog = page.get_by_role("dialog")
                for i, node in enumerate((ALPHA, BETA)):
                    page.goto(origin + "/#/recipes")
                    open_kokoro(page)
                    dialog.get_by_label(re.compile("目标算力节点|目标显卡")).select_option(node)
                    if not i:
                        expect(switch(dialog)).to_be_enabled()
                        switch(dialog).click()
                        expect(dialog.get_by_role("button", name="确认一键部署", exact=True)).to_be_disabled()
                        dialog.get_by_role("checkbox", name=re.compile("我确认共用密钥")).check()
                    else:
                        expect(switch(dialog)).to_be_disabled()
                        expect(dialog.get_by_role("checkbox", name=re.compile("我确认共用密钥"))).to_have_count(0)
                    expect(switch(dialog)).to_have_attribute("aria-checked", "true")
                    with page.expect_response(origin + "/api/recipes/deploy") as deployed:
                        dialog.get_by_role("button", name="确认一键部署", exact=True).click()
                    self.assertTrue(deployed.value.ok, deployed.value.status)
                    submitted = deployed.value.request.post_data_json
                    self.assertEqual(submitted.get("expected_binding"), "fixed" if i else "independent")
                    result = deployed.value.json()
                    self.assertTrue(result["fixed_model_key"])
                    if i:
                        self.assertNotIn("fixed_model_key", submitted)
                        self.assertTrue(result["gateway_access"]["api_key"] == key)
                    else:
                        self.assertIs(submitted["fixed_model_key"], True)
                        key = result["gateway_access"]["api_key"]
                        self.assertTrue(key)
                        page.goto(origin + "/#/deployments")
                        page.get_by_role("button", name="下线停服", exact=True).click()
                        expect(dialog).to_contain_text("保留")
                        with page.expect_response(origin + "/api/recipes/deployments/" + result["id"] + "/stop") as stopped:
                            dialog.get_by_role("button", name="确认下线停服").click()
                        self.assertTrue(stopped.value.ok)
                        expect(page.locator("article.deployment")).to_have_count(0)
                        page.get_by_role("button", name=re.compile("^已结束")).click()
                        history = page.locator("article.deployment")
                        expect(history).to_have_count(1)
                        expect(switch(history)).to_have_count(0)
                        expect(history.get_by_role("button", name="复制专属接口密钥")).to_have_count(0)
                        history.get_by_role("button", name="客户端接入指南", exact=True).click()
                        history.get_by_role("button", name="复制终端调用命令", exact=True).click()
                        self.assertFalse(key in page.evaluate("window.clip") or key in history.inner_html())


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
