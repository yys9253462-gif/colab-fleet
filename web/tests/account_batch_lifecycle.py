"""保持批次弹窗开启验证自然到期与并行删除，仅访问临时演练数据库。"""
import re
import sqlite3
import sys
import unittest
from contextlib import closing
from datetime import datetime, timedelta, timezone
from pathlib import Path

from playwright.sync_api import expect

from browser_simulation import login, simulation


def account(api, headers, label):
    result = api.post("/api/accounts", headers=headers, data={
        "alias": label, "email": label + "@example.invalid", "cu_balance": 0, "role": "compute"})
    assert result.ok, "演练账号未创建"
    return "/api/accounts/" + result.json()["id"] + "/batches"


def grant(api, headers, endpoint, note, amount, days):
    result = api.post(endpoint, headers=headers, data={"note": note, "granted_cu": amount, "valid_days": days})
    assert result.ok, "演练批次未创建"
    return result.json()["id"]


def card(page, alias):
    return page.locator(".nexus-card-hover").filter(has=page.get_by_text(alias, exact=True))


def block(page, label):
    return page.get_by_text(label, exact=True).locator("../../..")


class AccountBatchLifecycleTest(unittest.TestCase):
    def test_expiry_updates_the_open_modal(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, api, headers, data):
                endpoint = account(api, headers, "r58-expiry")
                early = grant(api, headers, endpoint, "靠前到期批次", 11, 1)
                grant(api, headers, endpoint, "仍可使用批次", 22, 40)
                ctx = login(browser, width, origin, password)
                try:
                    page = ctx.new_page()
                    page.goto(origin + "/#/accounts")
                    opener = card(page, "r58-expiry").get_by_role("button", name="批次", exact=True)
                    opener.wait_for()
                    cutoff = datetime.now(timezone.utc).replace(microsecond=0) + timedelta(seconds=6)
                    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                        db.execute("UPDATE cu_batches SET expires_at=? WHERE id=?", (cutoff.strftime("%Y-%m-%dT%H:%M:%SZ"), early))
                    def oracle():
                        response = api.get(endpoint, headers=headers)
                        self.assertTrue(response.ok)
                        return response.json()

                    before = oracle()
                    self.assertEqual((before["active_balance"], before["expiring_soon_cu"]), (33, 11))
                    opener.click()
                    dlg = page.get_by_role("dialog")
                    balance = dlg.get_by_text(re.compile("^(当前活跃余额|本地批次余额)$")).locator("..")
                    expiring = dlg.get_by_text("14 天内临期", exact=True).locator("../..")
                    totals = dlg.get_by_text("有效批次数", exact=True).locator("../..")
                    first, second = block(dlg, "靠前到期批次"), block(dlg, "仍可使用批次")
                    expect(balance).to_contain_text("33.0 计算单元")
                    expect(expiring).to_contain_text("11.0 计算单元")
                    expect(first).to_contain_text("#1 优先扣减")
                    expect(second).to_contain_text("#2")
                    self.assertEqual(totals.get_by_text("2 笔", exact=True).count(), 1)
                    # 使用真实服务时钟。到期后先观察没有任何交互的浏览器，再用独立 GET 读取后端。
                    remaining_ms = int((cutoff - datetime.now(timezone.utc)).total_seconds() * 1000)
                    self.assertGreater(remaining_ms, 0, "夹具未能在到期前完成初次观察")
                    page.wait_for_timeout(remaining_ms + 120)
                    try:
                        expect(balance).to_contain_text("22.0 计算单元", timeout=3000)
                    except AssertionError:
                        pass
                    observed = (balance.get_by_text("22.0 计算单元", exact=True).count(),
                                expiring.get_by_text("0.0 计算单元", exact=True).count(),
                                totals.get_by_text("1 笔", exact=True).count(),
                                totals.get_by_text("可清理 1 笔", exact=True).count(),
                                first.get_by_text("已过期", exact=True).count(),
                                first.get_by_text("#1 优先扣减", exact=True).count(),
                                second.get_by_text("#1 优先扣减", exact=True).count(),
                                dlg.get_by_role("button", name="去消纳", exact=True).count())
                    after = oracle()
                    self.assertEqual((after["active_balance"], after["expiring_soon_cu"]), (22, 0))
                    self.assertEqual(observed, (1, 1, 1, 1, 1, 0, 1, 0),
                                     "打开中的汇总、有效数量、先进先出顺位或消纳入口未跟随后端到期")
                    self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
                finally:
                    ctx.close()
            self.assertFalse(Path(data).exists())

    def test_each_batch_stays_pending_until_its_own_delete_finishes(self):
        for width in (1440, 390):
            for case in ("先成功甲再重试乙", "先失败乙并重试", "乙先成功"):
                with self.subTest(width=width, case=case), simulation(BINARY) as (origin, password, browser, api, headers, data):
                    endpoint = account(api, headers, "r58-owner")
                    sibling = account(api, headers, "r58-other")
                    grant(api, headers, sibling, "其他账号独立备注", 67, 45)
                    ids = {key: grant(api, headers, endpoint, key+"演练额度", amount, 30)
                           for key, amount in (("甲", 11), ("乙", 22))}
                    ctx = login(browser, width, origin, password)
                    try:
                        self.delete_case(ctx.new_page(), origin, api, headers, endpoint, sibling, ids, case)
                    finally:
                        ctx.close()
                self.assertFalse(Path(data).exists())

    def test_entering_expiry_window_keeps_active_balance(self):
        for width in (1440, 390):
            with self.subTest(width=width), simulation(BINARY) as (origin, password, browser, api, headers, data):
                endpoint = account(api, headers, "r58-window")
                batch_id = grant(api, headers, endpoint, "进入临期窗口", 13, 15)
                ctx = login(browser, width, origin, password)
                try:
                    page = ctx.new_page()
                    page.goto(origin + "/#/accounts")
                    opener = card(page, "r58-window").get_by_role("button", name="批次", exact=True)
                    opener.wait_for()
                    entrance = datetime.now(timezone.utc).replace(microsecond=0) + timedelta(seconds=6)
                    expires = entrance + timedelta(days=14)
                    with closing(sqlite3.connect(Path(data, "nexus_v2.db"))) as db, db:
                        db.execute("UPDATE cu_batches SET expires_at=? WHERE id=?", (expires.strftime("%Y-%m-%dT%H:%M:%SZ"), batch_id))
                    before = api.get(endpoint, headers=headers).json()
                    self.assertEqual((before["active_balance"], before["expiring_soon_cu"]), (13, 0))
                    opener.click()
                    dlg = page.get_by_role("dialog")
                    expiring = dlg.get_by_text("14 天内临期", exact=True).locator("../..")
                    expect(expiring).to_contain_text("0.0 计算单元")
                    remaining = int((entrance - datetime.now(timezone.utc)).total_seconds() * 1000)
                    self.assertGreater(remaining, 0)
                    page.wait_for_timeout(remaining + 120)
                    try:
                        expect(expiring).to_contain_text("13.0 计算单元", timeout=3000)
                    except AssertionError:
                        pass
                    observed = (expiring.get_by_text("13.0 计算单元", exact=True).count(),
                                dlg.get_by_role("button", name="去消纳", exact=True).count(),
                                block(dlg, "进入临期窗口").get_by_text(re.compile("临期.*剩 14 天")).count())
                    after = api.get(endpoint, headers=headers).json()
                    self.assertEqual((after["active_balance"], after["expiring_soon_cu"]), (13, 13))
                    self.assertEqual(observed, (1, 1, 1), "跨入 14 天窗口后，临期金额或额度提示没有更新")
                finally:
                    ctx.close()
            self.assertFalse(Path(data).exists())

    def delete_case(self, page, origin, api, headers, endpoint, sibling, ids, case):
        held, calls, errors = {}, [], []
        page.set_default_timeout(4500)
        page.on("pageerror", lambda _: errors.append(True))
        base = origin + endpoint + "/"

        def hold(route):
            if route.request.method != "DELETE":
                route.continue_()
                return
            key = next((key for key, value in ids.items() if route.request.url == base + value), None)
            self.assertIsNotNone(key)
            held[key] = route
            calls.append(key)

        page.route(base + "*", hold)
        page.goto(origin + "/#/accounts")
        card(page, "r58-owner").get_by_role("button", name="批次", exact=True).click()
        dialog = page.get_by_role("dialog")
        close = dialog.get_by_role("button", name="关闭弹窗", exact=True)
        rows = {k: block(dialog, k+"演练额度") for k in ids}

        def confirm(key):
            rows[key].get_by_role("button", name="删除", exact=True).click()
            with page.expect_request(lambda req: req.method == "DELETE" and req.url == base + ids[key]):
                rows[key].get_by_role("button", name="确认删除？", exact=True).click()

        def pending(key):
            btn = rows[key].get_by_role("button", name="删除中", exact=True)
            return btn.count() == 1 and btn.is_disabled()

        def reply(key, ok):
            with page.expect_response(lambda res: res.request.method == "DELETE" and res.url == base + ids[key]) as res:
                if ok:
                    held.pop(key).continue_()
                else:
                    held.pop(key).fulfill(status=503, json={"detail":"合成批次暂时无法删除"})
            self.assertEqual(res.value.status, 200 if ok else 503)
            if ok:
                rows[key].wait_for(state="detached")
            else:
                page.get_by_text("删除算力批次失败", exact=True).wait_for()
                rows[key].get_by_role("button", name="删除", exact=True).wait_for()

        confirm("甲")
        confirm("乙")
        both = (pending("甲"), pending("乙"), close.is_disabled())
        if case == "先成功甲再重试乙":
            reply("甲", True)
            remaining = (pending("乙"), close.is_disabled())
            reply("乙", False)
            confirm("乙")
            reply("乙", True)
        else:
            reply("乙", case == "乙先成功")
            remaining = (pending("甲"), close.is_disabled())
            if case == "先失败乙并重试":
                confirm("乙")
                reply("乙", True)
            reply("甲", True)
        self.assertEqual(both, (True, True, True), "并行删除开始后已有在途批次恢复了删除按钮")
        self.assertEqual(remaining, (True, True), "其他回执提前解除了仍在途的批次及弹窗")
        self.assertEqual(calls.count("甲"), 1)
        self.assertEqual(calls.count("乙"), 1 if case == "乙先成功" else 2)
        self.assertFalse(api.get(endpoint, headers=headers).json()["items"])
        self.assertTrue(close.is_enabled())
        close.click()
        card(page, "r58-other").get_by_role("button", name="批次", exact=True).click()
        page.get_by_text("其他账号独立备注", exact=True).wait_for()
        self.assertEqual(api.get(sibling, headers=headers).json()["active_balance"], 67)
        self.assertFalse(errors)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
