"""用同一份演练程序对照批次接口和表单的取整、边界及显示精度。"""

import re
import sys
import unittest

from playwright.sync_api import TimeoutError as BrowserTimeout

from browser_simulation import login, simulation


CASES = [
    ("最小已存批次", "0.0001", 0.0001),
    ("半单位向上取整", "0.00005", 0.0001),
    ("普通四位小数", "12.34567", 12.3457),
    ("单笔百万", "1000000", 1000000),
    ("上限四舍五入", "1000000.00004", 1000000),
    ("取整为零", "0.00004", None),
    ("取整后超过上限", "1000000.00006", None),
    ("普通整数", "37", 37),
]


def amount_text(value):
    number = f"{value:,.4f}".rstrip("0").rstrip(".")
    return number if "." in number else number + ".0"


class AccountBatchAmountTest(unittest.TestCase):
    def test_form_and_api_amounts(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            def new_account(alias, key):
                created = api.post("/api/accounts", headers=headers, data={
                    "alias": alias, "email": key + "@example.invalid", "cu_balance": 0,
                })
                self.assertTrue(created.ok)
                return "/api/accounts/" + created.json()["id"] + "/batches"

            oracle = new_account("接口对照", "oracle")
            for name, raw, expected in CASES:
                receipt = api.post(oracle, headers=headers, data={"granted_cu": float(raw), "valid_days": 7, "note": name})
                if expected is None:
                    self.assertEqual(receipt.status, 400)
                else:
                    self.assertTrue(receipt.ok)
                    self.assertEqual(receipt.json()["granted_cu"], expected)

            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for i, (name, raw, amount) in enumerate(CASES):
                        with self.subTest(width=width, case=name):
                            alias = f"{name}-{width}"
                            endpoint = new_account(alias, f"fixture-{width}-{i}")
                            preset = name == "最小已存批次"
                            if preset:
                                self.assertTrue(api.post(endpoint, headers=headers, data={
                                    "granted_cu": amount, "valid_days": 7, "note": name}).ok)
                            page = context.new_page()
                            try:
                                self.check(page, origin, endpoint, alias, raw, amount, preset)
                                stored = api.get(endpoint, headers=headers).json()
                                self.assertEqual(stored["total"], 0 if amount is None else 1)
                                self.assertEqual(stored["active_balance"], amount or 0)
                                self.assertEqual(stored["expiring_soon_cu"], amount or 0)
                            finally:
                                page.close()
                finally:
                    context.close()

    def check(self, page, origin, endpoint, alias, raw, amount, preset):
        errors, writes = [], []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("console", lambda m: errors.append(m.text) if m.type == "error" else None)
        page.on("request", lambda r: writes.append(r.method) if r.method == "POST" and r.url.endswith(endpoint) else None)
        page.goto(origin + "/#/accounts")
        card = page.locator(".nexus-card-hover").filter(has=page.get_by_text(alias, exact=True))
        card.get_by_role("button", name="批次", exact=True).click()
        dialog = page.get_by_role("dialog")
        granted = dialog.get_by_role("spinbutton").first
        granted.wait_for()
        if not preset:
            granted.fill(raw)
            dialog.get_by_role("spinbutton").nth(1).fill("7")
            submit = dialog.get_by_role("button", name="补录批次", exact=True)
            if amount is None:
                submit.click()
                self.assertTrue(dialog.get_by_role("alert").is_visible(), "无效额度未给出中文行内提示")
                self.assertEqual(writes, [])
            else:
                try:
                    with page.expect_response(lambda r: r.request.method == "POST" and r.url.endswith(endpoint), timeout=1800) as got:
                        submit.click()
                except BrowserTimeout:
                    self.fail(f"批次 API 接受 {raw}，网页表单却拦截了提交")
                self.assertTrue(got.value.ok)
                self.assertEqual(got.value.json()["granted_cu"], amount)
                self.assertEqual(writes, ["POST"])
        if amount is not None:
            dialog.get_by_text("1 笔", exact=True).wait_for()
            text = amount_text(amount)
            unit = text + " 计算单元"
            balance = dialog.get_by_text(re.compile("^(当前活跃余额|本地批次余额)$")).locator("..")
            expiring = dialog.get_by_text("14 天内临期", exact=True).locator("../..")
            expected = (balance.get_by_text(unit, exact=True).is_visible(),
                        expiring.get_by_text(unit, exact=True).is_visible(),
                        dialog.get_by_text(f"{text} / {text} 计算单元", exact=True).is_visible())
            self.assertEqual(expected, (True, True, True), f"有效余额、临期汇总和明细未准确显示 {text} CU")
        self.assertFalse(errors, "出现意外浏览器错误")
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
