"""抢卡面板本地 Chromium 演练。运行：python web/tests/racer_experience.py <二进制路径>。"""

import json
import re
import sqlite3
import sys
import time
import unittest
from contextlib import closing
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


def add_account(api, headers, alias, balance=100):
    result = api.post("/api/accounts", headers=headers, data={
        "alias": alias, "email": alias + "@example.invalid", "tier": "pro",
        "role": "compute", "cu_balance": balance,
    })
    assert result.ok, f"创建演练账号失败 HTTP {result.status}"
    return result.json()["id"]


def fixture_sql(data, query, args=()):
    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as conn, conn:
        conn.execute(query, args)


def history_item(key, name, status, message, event):
    time_iso = "2026-05-01T04:00:00Z"
    return dict(id=key, name=name, status=status, mode="simulation", gpu_priority=["T4-16GB"],
                created_at=time_iso, logs=[dict(seq=1, task_id=key, attempt=1, timestamp=time_iso,
                                               type=event, message=message, region="JP")])


TIERS = [
    ("G4-Blackwell", "G4-Blackwell-96GB", 96),
    ("H100", "H100-80GB", 80),
    ("A100-80G", "A100-80GB", 80),
    ("A100-40G", "A100-40GB", 40),
    ("L4", "L4-24GB", 24),
    ("T4", "T4-16GB", 16),
]


def click_post(page, button, path):
    with page.expect_response(lambda r: r.request.method == "POST" and r.url.endswith(path)) as req:
        button.click()
    result = req.value
    assert result.ok, f"{path} 返回 HTTP {result.status}"
    return result.json(), result.request.post_data_json


def wait_for_task(api, headers, task_id, status):
    deadline = time.monotonic() + 6
    while time.monotonic() < deadline:
        res = api.get("/api/racer/tasks?limit=50", headers=headers)
        assert res.ok
        task = next((t for t in res.json()["items"] if t["id"] == task_id), None)
        if task and task["status"] == status:
            return task
        if task and task["status"] in ("failed", "succeeded", "cancelled"):
            raise AssertionError(f"预期 {status}，实际 {task['status']}，日志 {[e['message'] for e in task['logs']]}")
        time.sleep(.1)
    raise AssertionError(f"任务没有进入 {status}")


def stop_simulated_winner(api, headers, task):
    result = api.post(f"/api/pool/nodes/{task['winner_node_id']}/stop", headers=headers,
                      data={"reason": "浏览器演练结束"})
    assert result.ok, f"停止演练节点失败 HTTP {result.status}"


class RacerBrowserTest(unittest.TestCase):
    def test_zero_cu_live_eligibility_and_quota_message(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            add_account(api, headers, "sample")
            view = api.get("/api/accounts", headers=headers).json()
            view["mode"] = "live"
            template = dict(view["items"][0], cli_managed=True, cu_balance_reported=True, cu_balance=0)
            states = {
                "zero": {}, "paid": {"cu_balance": 0.5}, "unknown": {"cu_balance_reported": False},
                "public": {"cli_web_oauth": True}, "unmanaged": {"cli_managed": False},
                "storage": {"role": "storage"}, "busy": {"active_gpu_count": 1},
                "frozen": {"status": "frozen"}, "cooling": {"cooldown_until": "2099-01-01T00:00:00Z"},
            }
            view["items"] = [dict(template, id=key, alias=key, **changes) for key, changes in states.items()]
            reason = "Google 返回 T4 配额不足，本次申请已停止。"
            history = history_item("zero-quota", "上次 T4 申请", "failed", reason, "task_failed")
            history.update(zero_cu_t4=True, account_ids=["zero"], mode="live")
            context = login(browser, 390, origin, password)
            try:
                page = context.new_page()
                page.route("**/api/accounts", lambda r: r.fulfill(json=view))
                page.route("**/api/racer/tasks?*", lambda r: r.fulfill(json={"items": [history], "total": 1}))
                page.goto(origin + "/#/racer?zero_cu_t4=1")
                selector = page.get_by_label("零余额账号", exact=True)
                expect(selector.locator("option")).to_have_count(2)
                expect(selector.locator('option[value="zero"]')).to_have_count(1)
                expect(page.get_by_text("官方接口无法锁定免费配额", exact=False)).to_be_visible()
                expect(page.locator("p").filter(has_text=reason).first).to_be_visible()
                selector.select_option("zero")
                submit = page.get_by_role("button", name="申请一次 T4")
                mismatch = "运行模式已切换，请刷新后重新确认。"
                page.route("**/api/racer/start", lambda r: r.fulfill(status=409, json={"detail": mismatch}))
                with page.expect_request(lambda req: req.method == "POST" and req.url.endswith("/api/racer/start")) as attempt:
                    submit.click()
                self.assertEqual(attempt.value.post_data_json["expected_mode"], "live")
                expect(page.get_by_text(mismatch, exact=True)).to_be_visible()
                view["items"][0]["cu_balance"] = 1
                page.reload()
                expect(selector).to_be_disabled()
                expect(page.get_by_role("button", name="申请一次 T4")).to_be_disabled()
                expect(page.get_by_role("button", name="重试", exact=True)).to_be_disabled()
                expect(page.get_by_text("原账号当前不符合零余额 T4 的申请条件。")).to_be_visible()
            finally:
                context.close()

    def test_zero_cu_t4_single_attempt_and_retry(self):
        for width, entry, monitor in ((1440, "/#/racer", True), (390, "/#/racer?single=1", False)):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, api, headers, _):
                account = add_account(api, headers, "zero", balance=0)
                context = login(browser, width, origin, password)
                try:
                    page = context.new_page()
                    errors = []
                    page.on("pageerror", lambda exc: errors.append(str(exc)))
                    page.goto(origin + entry)
                    if width == 1440:
                        expect(page.get_by_role("button", name="启动并发抢卡")).to_be_disabled(timeout=2000)
                    page.get_by_role("link", name="0 CU · 尝试 T4", exact=True).click(timeout=3000)
                    submit = page.get_by_role("button", name="申请一次 T4", exact=True)
                    selector = page.get_by_label("零余额账号", exact=True)
                    expect(submit).to_be_disabled()
                    selector.select_option(account)
                    expect(page.get_by_text("当前为演练模式，仅模拟本次申请。")).to_be_visible()
                    check = page.get_by_role("checkbox", name="自动保活", exact=True)
                    expect(check).to_be_checked(timeout=2000)
                    if not monitor:
                        check.uncheck()
                    self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                    started, payload = click_post(page, submit, "/api/racer/start")
                    self.assertTrue(payload["zero_cu_t4"])
                    self.assertEqual(payload["expected_mode"], "simulation")
                    self.assertEqual(payload["account_ids"], [account])
                    self.assertEqual(payload["gpu_priority"], ["T4-16GB"])
                    self.assertEqual(payload["max_attempts"], 1)
                    self.assertFalse(payload["multi_region_enabled"])
                    self.assertFalse(payload.get("region_codes"))
                    self.assertTrue(payload["include_direct_region"])
                    self.assertEqual(payload["auto_keep_alive"], monitor)
                    won = wait_for_task(api, headers, started["id"], "succeeded")
                    self.assertTrue(won["zero_cu_t4"])
                    self.assertEqual((won["winner_account_id"], won["winner_gpu_type"]), (account, "T4-16GB"))
                    nodes = api.get("/api/pool/nodes", headers=headers).json()["items"]
                    self.assertEqual(next(n["keep_alive_enabled"] for n in nodes if n["id"] == won["winner_node_id"]), monitor)
                    stop_simulated_winner(api, headers, won)
                    page.reload()
                    retry = page.get_by_role("button", name="重试", exact=True)
                    expect(retry).to_be_enabled()
                    next_task, _ = click_post(page, retry, "/retry")
                    self.assertTrue(next_task["zero_cu_t4"])
                    second = wait_for_task(api, headers, next_task["id"], "succeeded")
                    self.assertEqual(second["account_ids"], [account])
                    nodes = api.get("/api/pool/nodes", headers=headers).json()["items"]
                    self.assertEqual(next(n["keep_alive_enabled"] for n in nodes if n["id"] == second["winner_node_id"]), monitor)
                    self.assertEqual(errors, [])
                finally:
                    context.close()

    def test_native_cli_region_limit_explains_parallel_requests(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, api, headers, _):
                owner = add_account(api, headers, "cli-owner")
                imported = api.post("/api/proxies/subscriptions", headers=headers, data={
                    "name": "演练出口", "auto_test": False,
                    "raw_content": "proxies:\n  - {name: '日本测试', type: socks5, server: 93.184.216.34, port: 1080}",
                })
                self.assertTrue(imported.ok)
                view = api.get("/api/accounts", headers=headers).json()
                view["mode"] = "live"
                view["items"][0].update(cli_managed=True, cli_web_oauth=False)
                context = login(browser, width, origin, password)
                try:
                    page = context.new_page()
                    page.route("**/api/accounts", lambda route: route.fulfill(json=view))
                    page.goto(origin + "/#/racer?account=" + owner)
                    expect(page.get_by_text("单账号每轮并发上限", exact=True)).to_be_visible()
                    expect(page.get_by_text("每个账号每轮可并发 1～6 路", exact=False)).to_be_visible()
                    expect(page.get_by_text("若释放未确认，请到显卡池核对计费", exact=False)).to_be_visible()
                    limit = page.get_by_title("每个账号每轮最多并发 2 路申请")
                    limit.click()
                    expect(limit).to_have_attribute("aria-pressed", "true")
                    self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                finally:
                    context.close()

    def test_unlimited_cli_account_can_request_inventory_check(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            add_account(api, headers, "owner")
            view = api.get("/api/accounts", headers=headers).json()
            view["mode"] = "live"
            view["items"][0].update(cli_managed=True, cli_web_oauth=False, active_gpu_count=1)
            context = login(browser, 390, origin, password)
            try:
                page = context.new_page()
                page.route("**/api/accounts", lambda route: route.fulfill(json=view))
                page.goto(origin + "/#/racer")
                rounds = page.get_by_role("spinbutton", name="最大轮数")
                rounds.fill("0")
                owner = page.locator(".account-choice").first
                expect(owner).to_be_enabled()
                owner.click()
                expect(owner).to_have_attribute("aria-pressed", "true")
                expect(page.get_by_text("云端仍有实例或消费时不会申请", exact=False)).to_be_visible()
                expect(page.get_by_text("核对通过后会再申请一张新卡，原池记录会保留", exact=False)).to_be_visible()
                rounds.fill("1")
                expect(owner).to_be_disabled()
                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
            finally:
                context.close()

    def test_abandon_stopped_pending_winner(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            saved = json.dumps({"Owned": {"AccountID": "removed", "Claim": {"Endpoint": "example-ep-43"}}}, separators=(",", ":"))
            fixture_sql(data, """INSERT INTO racer_tasks
                (id,name,mode,status,max_attempts,review_json,owner_id,owner_heartbeat_at,suspend_requested,created_at)
                VALUES ('recover-me','等候胜卡登记','simulation','cancelled',0,?,'fixture','2026-01-01',4102444800,'2026-01-01')""", (saved,))
            context = login(browser, 390, origin, password)
            try:
                page = context.new_page()
                sent = []
                path = "/api/racer/tasks/recover-me/abandon-winner"
                page.on("request", lambda req: sent.append(req.method) if req.url.endswith(path) else None)
                page.goto(origin + "/#/racer")
                button = page.get_by_role("button", name="放弃待登记", exact=True)
                expect(button).to_be_visible()
                button.click()
                expect(page.get_by_text("不会停止云端实例", exact=False)).to_be_visible()
                self.assertFalse(sent)
                with page.expect_response(lambda r: r.url.endswith(path)) as response:
                    page.get_by_role("button", name="确认放弃", exact=True).click()
                self.assertTrue(response.value.ok)
                expect(button).to_have_count(0)
                self.assertEqual(sent, ["POST"])
                items = api.get("/api/pool/nodes", headers=headers).json()["unlocated_winners"]
                self.assertEqual([item["endpoint"] for item in items], ["example-ep-43"])
                page.goto(origin + "/#/gpu-pool")
                expect(page.get_by_text("云端实例未定位", exact=False)).to_be_visible()
                close = page.get_by_role("button", name="已核对，关闭提示", exact=True)
                expect(close).to_be_visible()
                with page.expect_response(lambda r: r.url.endswith("/acknowledge")) as ack:
                    close.click()
                self.assertTrue(ack.value.ok)
                expect(close).to_have_count(0)
                page.reload()
                expect(page.get_by_text("管理显卡", exact=True)).to_be_visible()
                expect(page.get_by_text("云端实例未定位", exact=False)).to_have_count(0)
                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
            finally:
                context.close()

    def test_unlocated_endpoint_after_account_removed(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            view = api.get("/api/pool/nodes", headers=headers).json()
            view["unlocated_winners"] = [{"endpoint": "example-ep-43", "created_at": "2026-12-15T00:00:00Z"}]
            context = login(browser, 390, origin, password)
            try:
                page = context.new_page()
                page.route("**/api/pool/nodes", lambda r: r.fulfill(json=view))
                page.goto(origin + "/#/gpu-pool")
                expect(page.get_by_text("example-ep-43", exact=True)).to_be_visible()
                expect(page.get_by_text("云端实例未定位", exact=False)).to_be_visible()
            finally:
                context.close()

    def test_registered_email_change_needs_confirmation(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            owner = add_account(api, headers, "email-edit")
            view = api.get("/api/accounts", headers=headers).json()
            view["items"][0].update(active_gpu_count=1, cli_managed=False)
            context = login(browser, 390, origin, password)
            try:
                page = context.new_page()
                page.route("**/api/accounts", lambda r: r.fulfill(json=view))
                page.goto(origin + "/#/accounts")
                page.get_by_role("button", name="编辑", exact=True).first.click()
                email = page.locator("#acc-email-input")
                email.fill("other@example.invalid")
                consent = page.get_by_role("checkbox", name=re.compile("确认变更登记邮箱"))
                expect(consent).to_be_visible()
                save = page.get_by_role("button", name="保存账号", exact=True)
                expect(save).to_be_disabled()
                consent.check()
                email.fill("verified@example.invalid")
                expect(consent).not_to_be_checked()
                consent.check()
                with page.expect_response(lambda r: r.request.method == "PATCH" and r.url.endswith("/api/accounts/" + owner)) as res:
                    save.click()
                self.assertTrue(res.value.ok)
                self.assertTrue(res.value.request.post_data_json.get("confirm_node_owner_change"))
            finally:
                context.close()

    def test_accounts_with_cards_cannot_race_until_released(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, api, headers, _):
                owner = add_account(api, headers, "owner")
                spare = add_account(api, headers, "spare")
                context = login(browser, width, origin, password)
                try:
                    page = context.new_page()
                    errors = []
                    page.on("pageerror", lambda err: errors.append(str(err)))
                    page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
                    page.goto(origin + "/#/racer?gpu=T4&account=" + owner)
                    owner_chip = page.get_by_role("button", name=re.compile(r"^owner\b"))
                    spare_chip = page.get_by_role("button", name=re.compile(r"^spare\b"))
                    start = page.get_by_role("button", name="启动并发抢卡")
                    expect(owner_chip).to_be_enabled()
                    started, payload = click_post(page, start, "/api/racer/start")
                    # 同一账号两次正常启动之间需经过服务端的三秒防双击窗口。
                    owner_next_start = time.monotonic() + 3
                    self.assertEqual(payload["account_ids"], [owner])
                    won = wait_for_task(api, headers, started["id"], "succeeded")
                    self.assertEqual((won["winner_account_id"], won["winner_gpu_type"]), (owner, "T4-16GB"))

                    # 同一页面收到中签事件后立即反映占用；另一账号仍然空闲。
                    expect(owner_chip).to_be_disabled(timeout=8000)
                    expect(owner_chip).to_contain_text(re.compile(r"已有显卡.*1\s*张"))
                    expect(owner_chip).to_have_attribute("aria-pressed", "false")
                    expect(spare_chip).to_be_enabled()
                    expect(page.get_by_role("button", name="重试", exact=True)).to_be_disabled()
                    self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                    page.goto(origin + "/#/racer?single=1&account=" + owner)
                    selector = page.get_by_role("combobox", name="算力账号")
                    occupied = selector.locator(f'option[value="{owner}"]')
                    expect(occupied).to_have_js_property("disabled", True)
                    expect(occupied).to_contain_text("已有显卡")
                    expect(page.get_by_role("button", name="提交单次申请")).to_be_disabled()
                    selector.select_option(value=spare)
                    selector.press("Home")
                    expect(selector).to_have_value(spare)
                    expect(page.get_by_role("button", name="提交单次申请")).to_be_enabled()

                    # 显式传入的唯一账号已占卡，只有用户主动恢复全池才可选用其他账号。
                    page.goto(origin + "/#/racer?account=" + owner)
                    expect(owner_chip).to_be_disabled()
                    expect(start).to_be_disabled()
                    spare_chip.click()
                    expect(start).to_be_enabled()
                    spare_chip.click()
                    expect(start).to_be_disabled()
                    page.get_by_role("button", name="恢复全池").click()
                    expect(page.get_by_text("默认全池 1 个", exact=True)).to_be_visible()
                    started, _ = click_post(page, start, "/api/racer/start")
                    second = wait_for_task(api, headers, started["id"], "succeeded")
                    self.assertEqual(second["winner_account_id"], spare)
                    expect(spare_chip).to_be_disabled(timeout=8000)
                    expect(start).to_be_disabled()
                    expect(page.get_by_text("默认全池 0 个", exact=True)).to_be_visible()

                    stop_simulated_winner(api, headers, won)
                    page.reload()
                    expect(owner_chip).to_be_enabled()
                    expect(owner_chip).not_to_contain_text("已有显卡")
                    expect(spare_chip).to_be_disabled()
                    owner_chip.click()
                    expect(owner_chip).to_have_attribute("aria-pressed", "true")
                    expect(start).to_be_enabled()
                    page.goto(origin + f"/#/racer?accounts={spare},{owner}")
                    time.sleep(max(0, owner_next_start - time.monotonic()))
                    started, payload = click_post(page, start, "/api/racer/start")
                    self.assertEqual(payload["account_ids"], [owner])
                    reclaimed = wait_for_task(api, headers, started["id"], "succeeded")
                    self.assertEqual(reclaimed["winner_account_id"], owner)
                    self.assertEqual(errors, [])
                finally:
                    context.close()

    def test_six_gpu_types_and_task_controls(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            # 仅导入用于区域选择的元数据，关闭测活。演练分配器直接返回，不使用代理发起连接。
            raw = ("proxies:\n"
                   "  - {name: '日本东京测试', type: socks5, server: 93.184.216.34, port: 1080}\n"
                   "  - {name: '美国纽约测试', type: socks5, server: 93.184.216.35, port: 1080}")
            imported = api.post("/api/proxies/subscriptions", headers=headers, data={
                "name": "本地演练", "raw_content": raw, "auto_test": False,
            })
            self.assertTrue(imported.ok)
            self.assertEqual(imported.json()["imported_nodes"], 2)
            accounts = [add_account(api, headers, f"testgpu{i}") for i in range(6)]
            cooling = add_account(api, headers, "cooling")

            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    page = context.new_page()
                    errors = []
                    page.on("pageerror", lambda err: errors.append(str(err)))
                    page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
                    page.goto(origin + "/#/racer")
                    expect(page.get_by_role("button", name=re.compile("日本"))).to_be_visible()
                    page.get_by_role("button", name="全选推荐", exact=True).click()
                    direct = page.get_by_role("checkbox", name=re.compile("本机直连"))
                    direct.uncheck()
                    for country in ("日本", "美国"):
                        page.get_by_role("button", name=re.compile(country)).click()
                    start = page.get_by_role("button", name="启动并发抢卡")
                    with self.subTest(width=width, case="全部出口取消后不能偷偷直连"):
                        expect(start).to_be_disabled(timeout=900)
                        alert = page.get_by_role("alert").get_by_text("请选择至少一个可用代理地区，或允许本机直连。", exact=True)
                        expect(alert).to_be_visible(timeout=900)
                    direct.check()
                    expect(start).to_be_enabled()
                    direct.uncheck()
                    page.get_by_role("button", name="全选推荐", exact=True).click()
                    page.get_by_title("每个账号每轮最多并发 2 路申请").click()
                    page.get_by_role("checkbox", name=re.compile("胜出自动")).uncheck()
                    rounds = page.get_by_role("spinbutton", name="最大轮数")
                    rounds.fill("1")
                    for i, (short, gpu, vram) in enumerate(TIERS):
                        # 点掉旧优先队列后再选择该卡型；每一轮由 UI 提交并核对真实演练任务与节点。
                        remove = page.get_by_role("button", name="移出队列")
                        while remove.count():
                            remove.first.click()
                        start = page.get_by_role("button", name="启动并发抢卡")
                        expect(start).to_be_disabled()
                        page.get_by_role("button", name=re.compile(r"^" + short + r"\s")).click()
                        if i > 0:
                            page.get_by_role("button", name="恢复全池").click()
                        page.get_by_role("button", name=re.compile(f"^testgpu{i} ")).click()
                        started, payload = click_post(page, start, "/api/racer/start")
                        self.assertEqual(payload["gpu_priority"], [gpu])
                        self.assertEqual(payload["max_attempts"], 1)
                        self.assertEqual(payload["account_ids"], [accounts[i]])
                        self.assertEqual(set(payload["region_codes"]), {"US", "JP"})
                        self.assertTrue(payload["multi_region_enabled"])
                        self.assertFalse(payload["include_direct_region"])
                        self.assertEqual(payload["region_probe_concurrency"], 2)
                        task = wait_for_task(api, headers, started["id"], "succeeded")
                        self.assertEqual((task["winner_gpu_type"], task["winner_vram_gb"]), (gpu, vram))
                        res = api.get("/api/pool/nodes", headers=headers)
                        self.assertTrue(res.ok)
                        node = next(n for n in res.json()["items"] if n["id"] == task["winner_node_id"])
                        self.assertEqual((node["mode"], node["account_id"], node["gpu_type"], node["vram_total_gb"]),
                                         ("simulation", accounts[i], gpu, vram))
                        self.assertRegex(node["allocated_region"], "美国|日本")
                        self.assertFalse(node["keep_alive_enabled"])
                        winner = page.get_by_text(re.compile("胜出 " + re.escape(gpu))).first
                        expect(winner).to_be_visible(timeout=9000)
                        stop_simulated_winner(api, headers, task)
                    self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                    # 通过浏览器重排两个型号，再用冷却中的临时账号验证停止与恢复原参数。
                    page.get_by_role("button", name=re.compile(r"^L4\s")).click()
                    page.get_by_role("button", name="上移优先级").nth(1).click()
                    page.get_by_role("button", name="恢复全池").click()
                    page.get_by_role("button", name=re.compile("^cooling ")).click()
                    rounds.fill("0")
                    # 故障夹具在 StartTask 的准入后生效，给浏览器留出稳定可复现的取消窗口。
                    fixture_sql(data, """CREATE TRIGGER test_reversible_cooldown AFTER INSERT ON racer_tasks
                        BEGIN UPDATE accounts SET cooldown_until='2099-01-01T00:00:00Z' WHERE alias='cooling'; END""")
                    started, payload = click_post(page, start, "/api/racer/start")
                    self.assertEqual(payload["gpu_priority"], ["L4-24GB", "T4-16GB"])
                    self.assertEqual(payload["max_attempts"], 0)
                    notice = "停止前已抢到的卡会入池"
                    expect(page.get_by_text(notice, exact=False)).to_have_count(0)
                    reply, _ = click_post(page, page.get_by_role("button", name="立即停止"), "/api/racer/stop")
                    self.assertNotIn(notice, reply["message"])
                    task = wait_for_task(api, headers, started["id"], "cancelled")
                    self.assertFalse(task.get("winner_node_id"))
                    # 显式清除本地夹具的冷却，再从已停止的历史任务独立重试。
                    fixture_sql(data, "DROP TRIGGER test_reversible_cooldown")
                    fixture_sql(data, "UPDATE accounts SET cooldown_until=NULL WHERE id=?", (cooling,))
                    stopped = page.locator("div.group").filter(has=page.get_by_text("已停止", exact=True))
                    retried, _ = click_post(page, stopped.first.get_by_role("button", name="重试"), "/retry")
                    retry = wait_for_task(api, headers, retried["id"], "succeeded")
                    self.assertEqual(retry["gpu_priority"], payload["gpu_priority"])
                    self.assertEqual(retry["winner_gpu_type"], "L4-24GB")
                    self.assertEqual(set(retry["region_codes"]), {"US", "JP"})
                    res = api.get("/api/pool/nodes", headers=headers)
                    retry_node = next(n for n in res.json()["items"] if n["id"] == retry["winner_node_id"])
                    with self.subTest(width=width, case="重试保持胜出保活关闭"):
                        self.assertFalse(retry_node["keep_alive_enabled"])
                    stop_simulated_winner(api, headers, retry)
                    self.assertEqual(errors, [])
                finally:
                    context.close()

    def test_card_receipts_and_skipped_routes_live_and_history(self):
        task = history_item("route-detail", "出口逐卡回放", "succeeded", "开始申请", "probe")
        sequence = [
            ("gpu_attempt", "新加坡", "A5 申请 G4"),
            ("gpu_no_capacity", "新加坡", "A5 申请 G4 无库存（HTTP 503），下一张尝试 L4"),
            ("gpu_attempt", "新加坡", "A5 申请 L4"),
            ("gpu_receipt", "新加坡", "A5 申请 L4 获得分配（HTTP 200）"),
            ("winner_locked", "新加坡", "A5 锁定 L4-24GB"),
            ("gpu_skipped", "新加坡", "A5 同出口已有显卡胜出，跳过 T4"),
            ("gpu_skipped", "韩国", "A5 新加坡出口已胜出，跳过 G4"),
            ("gpu_skipped", "韩国", "A5 新加坡出口已胜出，跳过 L4"),
            ("gpu_skipped", "韩国", "A5 新加坡出口已胜出，跳过 T4"),
        ]
        events = [dict(task["logs"][0], seq=i, type=kind, region=region, message=msg)
                  for i, (kind, region, msg) in enumerate(sequence, 1)]
        with simulation(BINARY) as (origin, password, browser, _, _, data):
            fixture_sql(data, "INSERT INTO racer_tasks(id,name,status,mode,created_at,logs_json) VALUES(?,?,?,?,?,?)",
                        (task["id"], task["name"], task["status"], task["mode"], task["created_at"], json.dumps(events)))
            for width in (1440, 390):
                for live in (True, False):
                    with self.subTest(width=width, source="实时" if live else "历史"):
                        context = login(browser, width, origin, password)
                        try:
                            page = context.new_page()
                            errors = []
                            page.on("pageerror", lambda exc: errors.append(str(exc)))
                            if live:
                                # 空列表避免静态历史混入；通过真实 EventSource 接收本地合成的回执。
                                page.route("**/api/racer/tasks?*", lambda r: r.fulfill(json={
                                    "items": [], "running_count": 0, "total": 0, "won_count": 0}))
                            # 完整实时事件或与历史重叠的重播。重复的同一事件都只应计一次。
                            streamed = [events[1], events[0], *events[2:], events[1]] if live else [events[1]]
                            stream = "".join("event: racer\ndata: " + json.dumps(e) + "\n\n" for e in streamed)
                            page.route("**/api/racer/stream?*", lambda r: r.fulfill(
                                content_type="text/event-stream", body=stream))
                            page.goto(origin + "/#/racer")
                            if not live:
                                page.get_by_text(task["name"], exact=True).last.click()
                            expect(page.get_by_text(events[1]["message"], exact=True)).to_be_visible(timeout=3000)
                            unavailable = page.get_by_role("button", name="无库存 1 条", exact=True)
                            expect(unavailable).to_be_visible(timeout=1000)
                            unavailable.click()
                            expect(page.get_by_text(events[1]["message"], exact=True)).to_be_visible()
                            expect(page.get_by_text(events[3]["message"], exact=True)).to_have_count(0)
                            allocated = page.get_by_role("button", name="分配成功 1 条", exact=True)
                            allocated.click()
                            expect(page.get_by_text(events[3]["message"], exact=True)).to_be_visible()
                            expect(page.get_by_text(events[4]["message"], exact=True)).to_have_count(0)
                            skipped = page.get_by_role("button", name="未执行 4 条", exact=True)
                            skipped.click()
                            search = page.get_by_placeholder(re.compile("过滤日志"))
                            search.fill("韩国 T4")
                            expect(page.get_by_text(events[-1]["message"], exact=True)).to_be_visible()
                            expect(page.get_by_text(events[5]["message"], exact=True)).to_have_count(0)
                            expect(page.get_by_text(events[-2]["message"], exact=True)).to_have_count(0)
                            search.fill("")
                            by_region = page.get_by_label("按出口筛选日志")
                            by_region.select_option("韩国")
                            expect(page.get_by_role("button", name="未执行 3 条", exact=True)).to_be_visible()
                            expect(allocated).to_have_count(0)
                            expect(page.get_by_text(events[5]["message"], exact=True)).to_have_count(0)
                            by_region.select_option("")
                            skipped.click()
                            rendered = page.locator("div.group > span:last-child").all_text_contents()
                            messages = [e["message"] for e in events]
                            self.assertEqual([m.strip() for m in rendered if m.strip() in messages], messages)
                            row = page.get_by_text(events[-1]["message"], exact=True).locator("..")
                            self.assertTrue(row.evaluate("el => el.scrollWidth <= el.clientWidth + 1"))
                            self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                            self.assertEqual(errors, [])
                        finally:
                            context.close()

    def test_active_log_selection_and_stream_reconnect_fetch_details(self):
        task = history_item("active-detail", "运行中的验收任务", "running", "已启动", "task_started")
        # 列表只有开始记录；模拟超出 SSE 回放窗口的两份回执。
        def receipt(seq):
            return dict(task["logs"][0], seq=seq, type="gpu_no_capacity", message=f"第 {seq} 个旧回执")

        with simulation(BINARY) as (origin, password, browser, _, _, _):
            context = login(browser, 390, origin, password)
            try:
                page = context.new_page()
                full = [*task["logs"], receipt(2)]
                page.route("**/api/racer/tasks?*", lambda r: r.fulfill(json={
                    "items": [task], "running_count": 1, "total": 1, "won_count": 0}))
                page.route("**/api/racer/tasks/active-detail/logs", lambda r: r.fulfill(json={"logs": full}))
                page.goto(origin + "/#/racer")
                page.get_by_text(task["name"], exact=True).last.click()
                expect(page.get_by_text(full[-1]["message"], exact=True)).to_be_visible(timeout=2000)
                full.append(receipt(33))
                page.get_by_role("button", name="重连", exact=True).click()
                expect(page.get_by_text(full[-1]["message"], exact=True)).to_be_visible(timeout=2000)
                expect(page.get_by_role("button", name="无库存 2 条", exact=True)).to_be_visible()
            finally:
                context.close()

    def test_proxy_receipt_warning_points_to_account(self):
        with simulation(BINARY) as (origin, password, browser, _, _, data):
            task = history_item("pending-allocation", "回执待核对", "failed",
                                "代理连接中断，未收到分配回执；云端清单暂未列出本次会话", "release_unconfirmed")
            task["logs"][0].update(account_id="acc-demo", region="KR")
            cancelled = history_item("won-missing-peer", "胜出后待核对", "succeeded",
                                     "等待分配回执时申请被取消；云端清单暂未列出本次会话", "release_unconfirmed")
            fixture_sql(data, "INSERT INTO racer_tasks(id,name,status,mode,created_at,logs_json) VALUES(?,?,?,?,?,?)",
                        (cancelled["id"], cancelled["name"], cancelled["status"], cancelled["mode"], cancelled["created_at"], json.dumps(cancelled["logs"])))
            fixture_sql(data, "INSERT INTO racer_tasks(id,name,status,mode,created_at,logs_json) VALUES(?,?,?,?,?,?)",
                        (task["id"], task["name"], task["status"], task["mode"], task["created_at"], json.dumps(task["logs"])))
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.goto(origin + "/#/racer")
                        pending = page.locator(".recheck-notice")
                        expect(pending).to_have_count(2)
                        notice = pending.filter(has_text="代理中断，未确认是否开卡")
                        expect(notice).to_contain_text("代理中断，未确认是否开卡")
                        expect(notice).not_to_contain_text("尚未确认清理结果")
                        expect(pending.filter(has_text="取消时未收到回执")).to_have_count(1)
                        expect(notice.get_by_role("link", name="前往显卡池核对")).to_have_attribute("href", "#/gpu-pool?account=acc-demo")
                        self.assertLessEqual(page.evaluate("document.documentElement.scrollWidth"), width)
                    finally:
                        context.close()

    def test_cleanup_and_capacity_filters(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            task = history_item("test-routes", "地区结果", "failed", "本次 CLI 会话待核对", "release_unconfirmed")
            denied = dict(task["logs"][0], seq=2, type="probe_error", message="没有空闲显卡库存（503）")
            failed = dict(task["logs"][0], seq=3, type="task_failed", message="任务已结束")
            fixture_sql(data, "INSERT INTO racer_tasks(id,name,status,mode,created_at,logs_json) VALUES(?,?,?,?,?,?)",
                        (task["id"], task["name"], task["status"], task["mode"], task["created_at"],
                         json.dumps([*task["logs"], denied, failed])))
            for width in (1440, 390):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.goto(origin + "/#/racer")
                        page.get_by_text(task["name"], exact=True).last.click()
                        pending = page.get_by_role("button", name="待核对 1 条", exact=True)
                        unavailable = page.get_by_role("button", name="无库存 1 条", exact=True)
                        expect(pending).to_be_visible(timeout=1000)
                        pending.click()
                        expect(page.get_by_text(denied["message"], exact=True)).to_have_count(0)
                        unavailable.click()
                        expect(page.get_by_text(denied["message"], exact=True)).to_be_visible()
                        expect(page.get_by_text(task["logs"][0]["message"], exact=True)).to_have_count(0)
                        unavailable.click()
                        expect(page.get_by_text(failed["message"], exact=True)).to_be_visible()
                    finally:
                        context.close()

    def test_long_saved_history_with_winner_and_cleanup_warning(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, data):
            task = history_item("saved", "旧演练任务", "succeeded", "首轮运行时释放待核对", "release_unconfirmed")
            events = task["logs"] + [dict(seq=i, task_id="saved", attempt=i, type="probe", message=f"历史事件 {i}",
                                          timestamp=task["created_at"]) for i in range(2, 451)]
            statement = """INSERT INTO racer_tasks(id,name,status,mode,created_at,logs_json,logs_tail_json)
                VALUES(?,?,'succeeded',?,?,?,?)"""
            fixture_sql(data, statement, ("saved", task["name"], "simulation", "2026-05-01", json.dumps(events),
                                          json.dumps(events[-12:])))
            fixture_sql(data, statement, ("newer", "新演练任务", "simulation", "2026-05-02", "[]", "[]"))
            fixture_sql(data, statement, ("other", "其他模式任务", "live", "2026-05-02", "[]", "[]"))
            listed = api.get("/api/racer/tasks", headers=headers).json()["items"]
            short = next(t for t in listed if t["id"] == "saved")
            self.assertEqual(len(short["logs"]), 12)
            with self.subTest(case="详情只读取当前模式且要求登录"):
                endpoint = "/api/racer/tasks/saved/logs"
                self.assertEqual(api.get(endpoint).status, 401)
                self.assertEqual(api.get("/api/racer/tasks/other/logs", headers=headers).status, 404)
                self.assertEqual(api.get("/api/racer/tasks/missing/logs", headers=headers).status, 404)
                full = api.get(endpoint, headers=headers)
                self.assertTrue(full.ok)
                self.assertEqual(len(full.json()["logs"]), len(events))
            for width in (1440, 390):
                with self.subTest(width=width, case="历史中签任务可查第一条释放告警"):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.goto(origin + "/#/racer")
                        card = page.locator("div.group").filter(has=page.get_by_text(task["name"], exact=True))
                        # 切换到新任务后才返回旧任务详情，旧请求不得覆盖当前终端。
                        pattern = "**/api/racer/tasks/saved/logs"
                        held = []
                        page.route(pattern, lambda route: held.append(route))
                        with page.expect_request(pattern, timeout=2500):
                            card.get_by_text(task["name"], exact=True).click()
                        page.get_by_text("新演练任务", exact=True).click()
                        held[0].fulfill(json={"logs": events})
                        expect(page.get_by_text(events[0]["message"], exact=True)).to_have_count(0)
                        page.unroute(pattern)
                        card.get_by_text(task["name"], exact=True).click()
                        expect(card.get_by_text("抢卡胜出", exact=True)).to_be_visible()
                        page.get_by_placeholder(re.compile("过滤日志")).fill("首轮运行时")
                        expect(page.get_by_text(events[0]["message"], exact=True)).to_be_visible(timeout=2500)
                        expect(card.get_by_role("link", name="前往显卡池核对")).to_be_visible()
                    finally:
                        context.close()

    def test_replay_validation_and_deep_links(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            targets = {390: add_account(api, headers, "alpha"), 1440: add_account(api, headers, "bravo")}
            tasks = [
                history_item("a", "进行中样本", "running", "仅属于进行中任务的探测记录", "probe"),
                history_item("b", "清理待核对样本", "failed", "仅属于待核对任务的清理记录", "release_unconfirmed"),
            ]
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    page = context.new_page()
                    page.route("**/api/racer/tasks?*", lambda r: r.fulfill(json={
                        "items": tasks, "running_count": 1, "total": 2, "won_count": 0,
                    }))
                    page.goto(origin + "/#/racer")
                    page.get_by_text("进行中样本", exact=True).click()
                    previous = page.get_by_text(tasks[0]["logs"][0]["message"], exact=True)
                    expect(previous).to_be_visible()
                    page.get_by_text("清理待核对样本", exact=True).click()
                    expect(page.get_by_text(tasks[1]["logs"][0]["message"], exact=True)).to_be_visible()
                    with self.subTest(width=width, case="历史日志隔离"):
                        expect(previous).to_have_count(0, timeout=900)
                    with self.subTest(width=width, case="回看时隐藏其他任务探测进度"):
                        expect(page.locator(".terminal-progress")).to_have_count(0, timeout=900)
                    with self.subTest(width=width, case="需要核对的实例有明确状态与入口"):
                        expect(page.get_by_text("待核对云端实例", exact=True).first).to_be_visible(timeout=900)
                        link = page.get_by_role("link", name="前往显卡池核对", exact=True)
                        expect(link).to_have_attribute("href", re.compile("gpu-pool"), timeout=900)
                    page.get_by_placeholder(re.compile("过滤日志")).fill("无匹配样本")
                    with self.subTest(width=width, case="过滤无匹配"):
                        expect(page.get_by_text(re.compile("没有匹配的日志"))).to_be_visible(timeout=900)
                    page.get_by_role("button", name="清空过滤词").click()
                    page.route("**/api/racer/history/clear", lambda r: r.fulfill(
                        status=500, json={"detail": "演练清空失败"}))
                    with page.expect_response("**/api/racer/history/clear"):
                        page.get_by_title("一键清空当前终端与服务端实时事件回放").click()
                    with self.subTest(width=width, case="清空失败保留回看内容"):
                        expect(page.get_by_text(tasks[1]["logs"][0]["message"], exact=True)).to_be_visible(timeout=900)
                    page.get_by_role("spinbutton", name="最大轮数").fill("-1")
                    with self.subTest(width=width, case="负数轮次禁止启动"):
                        expect(page.get_by_role("button", name="启动并发抢卡")).to_be_disabled(timeout=900)

                    target = targets[width]
                    page.goto(origin + "/#/racer?single=1&gpu=L4&account=" + target)
                    with self.subTest(width=width, case="单次链接选中指定账号和卡型"):
                        expect(page.get_by_label("算力账号", exact=True)).to_have_value(target, timeout=1000)
                        expect(page.get_by_label("显卡型号", exact=True)).to_have_value("L4-24GB", timeout=1000)
                        started, payload = click_post(page, page.get_by_role("button", name="提交单次申请"),
                                                      "/api/racer/start")
                        self.assertEqual(payload["account_ids"], [target])
                        self.assertFalse(payload["multi_region_enabled"])
                        self.assertEqual(payload["max_attempts"], 1)
                        won = wait_for_task(api, headers, started["id"], "succeeded")
                        self.assertEqual((won["winner_account_id"], won["winner_gpu_type"]), (target, "L4-24GB"))
                finally:
                    context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
