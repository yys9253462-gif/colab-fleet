"""使用合成账号核对账户卡布局、隐私、操作和筛选。"""

import sys
import unittest
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


def sample_accounts():
    items = []
    for i, amount in enumerate((194.1, 2055.4, 384.9, 419.4, 840.3, 211.2), 1):
        items.append(dict(id=f"sample-{i}", alias=f"A{i}", email=f"demo{i}@example.test",
                          tier="pro", role="compute", status="active", cli_managed=i > 3, cli_web_oauth=False,
                          active_gpu_count=int(i in (2, 5)), cu_balance_reported=True, cu_balance=amount,
                          recommended_gpu="A100-40GB" if i < 4 else "T4-16GB", has_credentials=True,
                          burn_rate_per_hour=12.35 if i in (2, 5) else 0, expiring_soon_cu=0, batches=[]))
    total = round(sum(a["cu_balance"] for a in items), 1)
    return dict(items=items, mode="simulation", total=len(items), total_cu_balance=total,
                usable_cu_balance=total, active_billing_nodes_count=2, total_burn_rate_cu_per_hour=24.7,
                pool_runway_hours_at_current_burn=total / 24.7)


class AccountCardsTest(unittest.TestCase):
    def test_card_alignment_privacy_and_controls(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1920, 1440, 390, 375):
                with self.subTest(width=width):
                    ctx = login(browser, width, origin, password)
                    try:
                        self.check(ctx.new_page(), origin, width)
                    finally:
                        ctx.close()

    def test_long_alias_and_expiring_balance(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            ctx = login(browser, 320, origin, password)
            try:
                page = ctx.new_page()
                data = sample_accounts()
                data["items"][0].update(alias="演练账号的超长别名", tier="pro_plus", expiring_soon_cu=12,
                                        recommended_gpu="A100-80GB")
                page.add_init_script("localStorage.setItem('nexus_v2_font_scale','135');localStorage.setItem('nexus_v2_privacy','0')")
                page.route(origin + "/api/accounts", lambda r: r.fulfill(json=data))
                page.goto(origin + "/#/accounts")
                card = page.locator(".account-card").first
                expect(card).to_be_visible()
                alias = card.get_by_text("演练账号的超长别名", exact=True)
                label = alias.evaluate("el => [el.clientWidth, parseFloat(getComputedStyle(el).fontSize)]")
                self.assertGreaterEqual(label[0], label[1] * 2, "别名至少应容纳两个汉字")
                self.assertNotIn("计算单元 计算单元", page.locator("main").inner_text())
                expect(card.get_by_role("group", name="各显卡档位预计可用时长").get_by_role("button")).to_have_count(5)
                self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
            finally:
                ctx.close()

    def check(self, page, origin, width):
        data = sample_accounts()
        for item in data["items"]:
            if item["id"] != "sample-4":
                item["email"] = item["email"].replace("@example.test", "@other.test")
        data["items"][3]["note"] = "合成备注4"
        errors, writes = [], []
        page.set_default_timeout(5500)
        page.on("pageerror", lambda e: errors.append(type(e).__name__))

        def route(r):
            if not r.request.url.startswith(origin + "/"):
                return r.abort()
            if urlsplit(r.request.url).path == "/api/accounts" and r.request.method == "GET":
                return r.fulfill(json=data)
            if r.request.method != "GET":
                writes.append(r.request.method)
                return r.abort()
            return r.continue_()

        page.route("**/*", route)
        page.add_init_script("localStorage.setItem('nexus_v2_privacy','1')")
        if width == 375:
            page.add_init_script("localStorage.setItem('nexus_v2_font_scale','125')")
        page.goto(origin + "/#/accounts")
        cards = page.locator(".account-card")
        expect(cards).to_have_count(6)
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))
        self.assertNotIn("demo1@", cards.first.inner_text())
        heights = cards.evaluate_all("""els => els.map(el => {
          const offset = e => Math.round(e.getBoundingClientRect().top - el.getBoundingClientRect().top)
          return [offset(el.querySelector('.account-tiers')), offset(el.querySelector('.action-group'))];
        })""")
        print(width, "时长和操作区纵向位置", heights, flush=True)
        self.assertEqual(heights, [heights[0]] * len(heights), "已有显卡标记不应使同规格账号错行")
        expect(cards.nth(1).get_by_role("button", name="已有显卡", exact=True)).to_be_disabled()
        expect(cards.first.get_by_role("button", name="去抢卡", exact=True)).to_be_enabled()
        more = cards.first.get_by_role("button", name="更多操作", exact=True)
        more.click()
        expect(cards.first.get_by_role("button", name="重新授权", exact=True)).to_be_visible()
        expect(cards.first.get_by_role("button", name="删除", exact=True)).to_be_visible()
        page.keyboard.press("Escape")
        expect(more).to_have_attribute("aria-expanded", "false")
        expect(more).to_be_focused()
        page.get_by_label("账号列表排序方式").select_option("balance_desc")
        expect(cards.first).to_contain_text("2,055.4 计算单元")
        # 隐私开启时只允许按卡片可见文本搜索，不能通过隐藏的邮箱、别名或备注推断身份。
        search = page.get_by_label("搜索算力账号")
        for hidden in ("demo4", "demo4@example.test", "A4", "合成备注4"):
            search.fill(hidden)
            expect(cards).to_have_count(0)
        search.fill("de***@example.test")
        expect(cards).to_have_count(1)
        expect(cards.first).to_contain_text("419.4 计算单元")
        expect(cards.first).not_to_contain_text("demo4@example.test")
        page.get_by_role("button", name="关闭隐私打码", exact=True).click()
        search.fill("demo4")
        expect(cards).to_have_count(1)
        expect(cards.first).to_contain_text("419.4 计算单元")
        cards.first.get_by_role("button", name="更多操作", exact=True).click()
        expect(cards.first.get_by_role("button", name="重新授权", exact=True)).to_have_count(0)
        expect(cards.first.get_by_role("button", name="重新命令行授权", exact=True)).to_be_visible()
        page.get_by_role("heading").first.click()
        expect(cards.first.get_by_role("button", name="更多操作", exact=True)).to_have_attribute("aria-expanded", "false")
        page.get_by_role("button", name="重置", exact=True).click()
        expect(cards).to_have_count(6)
        self.assertEqual(writes, [])
        self.assertEqual(errors, [])


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
