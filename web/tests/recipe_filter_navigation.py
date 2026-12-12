"""在临时演练面板检查配方分类可见性、计数和筛选联动，不部署模型。"""

import re
import sys
import unittest
from collections import Counter

from playwright.sync_api import expect

from browser_simulation import login, simulation


TYPES = {"全部最新": "all", "大语言模型": "llm", "无审查模型": "uncensored",
         "图像生成": "image", "视频生成": "video", "语音与音乐": "audio"}
CUSTOM = "演练导航 OrbitFixture"
LAYOUT = """group => {
  const box = group.getBoundingClientRect();
  const buttons = [...group.querySelectorAll('button')];
  function visible(el) {
    if (!el) return false;
    const r = el.getBoundingClientRect();
    return r.width > 0 && r.height > 0 && getComputedStyle(el).visibility === 'visible'
      && r.left >= Math.max(0, box.left) - 1 && r.right <= Math.min(innerWidth, box.right) + 1
      && r.top >= box.top - 1 && r.bottom <= box.bottom + 1;
  }
  return {
    overflow: Math.max(0, group.scrollWidth - group.clientWidth, document.documentElement.scrollWidth - innerWidth),
    complete: buttons.filter(b => visible(b) && visible(b.querySelector('.type-count'))).length,
    icons: buttons.filter(b => visible(b.querySelector('svg'))).length
  };
}"""


class RecipeFilterNavigationTest(unittest.TestCase):
    def test_filter_navigation(self):
        with simulation(BINARY) as (origin, password, browser, api, headers, _):
            catalog = api.get("/api/recipes", headers=headers)
            self.assertTrue(catalog.ok)
            items = catalog.json()["items"]
            # 沿用接口的实际行结构，只在浏览器响应中增加第七类。
            sample = dict(items[0], id="nav-fixture", name=CUSTOM, category="custom", builtin=False)
            for width in (1920, 1440, 768, 390, 375):
                ctx = login(browser, width, origin, password)
                try:
                    page = ctx.new_page()
                    page.set_default_timeout(5000)
                    if width == 390:
                        page.add_init_script("localStorage.setItem('nexus_v2_font_scale','125')")
                    page.route("**/*", lambda r: r.continue_() if r.request.url.startswith(origin + "/") else r.abort())
                    page.goto(origin + "/#/recipes")
                    group = page.get_by_role("group", name="模型类型", exact=True)
                    cards = page.locator("article h3[title]")
                    expect(cards).to_have_count(len(items))
                    if width == 390:
                        expect(page.locator("html")).to_have_attribute("data-font-scale", "125")
                    if width < 640:
                        with self.subTest(width=width, action="收起筛选时无空行"):
                            body = page.locator(".filter-body")
                            gap = body.evaluate("""el => el.getBoundingClientRect().bottom -
                                el.querySelector('.filter-search').getBoundingClientRect().bottom -
                                parseFloat(getComputedStyle(el).paddingBottom)""")
                            self.assertLessEqual(gap, 1)
                    with self.subTest(width=width, categories=6):
                        self.layout(group, width, 6)
                    with self.subTest(width=width, action="分类计数"):
                        counts = Counter(item["category"] for item in items)
                        counts["all"] = len(items)
                        for label, key in TYPES.items():
                            button = group.get_by_role("button").filter(has_text=label)
                            expect(button.locator(".type-count")).to_have_text(str(counts[key]))
                            button.click()
                            expect(button).to_have_attribute("aria-pressed", "true")
                            expect(cards).to_have_count(counts[key])
                    page.route(origin + "/api/recipes", lambda r: r.fulfill(
                        json={"items": [*items, sample], "total": len(items) + 1}))
                    page.reload()
                    expect(cards).to_have_count(len(items) + 1)
                    with self.subTest(width=width, categories=7):
                        self.layout(group, width, 7)
                    with self.subTest(width=width, action="组合筛选"):
                        self.filters(page, group, cards, width, items)
                finally:
                    ctx.close()

    def layout(self, group, width, count):
        expect(group.get_by_role("button")).to_have_count(count)
        info = group.evaluate(LAYOUT)
        print(f"{width}px {count} 类，完整显示 {info['complete']}，图标 {info['icons']}，横向溢出 {info['overflow']}px", flush=True)
        self.assertLessEqual(info["overflow"], 1)
        self.assertEqual(info["complete"], count)
        self.assertEqual(info["icons"], count)

    def filters(self, page, group, cards, width, items):
        group.get_by_role("button").filter(has_text="自定义配方").click()
        expect(cards).to_have_count(1)
        expect(cards.first).to_have_attribute("title", CUSTOM)
        page.get_by_role("button", name="收藏模型", exact=True).click()
        group.get_by_role("button").filter(has_text="全部最新").click()
        search = page.get_by_label("搜索模型配方", exact=True)
        page.keyboard.press("/")
        expect(search).to_be_focused()
        search.fill("OrbitFixture")
        expect(cards).to_have_count(1)
        search.press("Escape")
        expect(search).to_have_value("")
        expect(cards).to_have_count(len(items) + 1)
        sort = page.get_by_label("排序方式", exact=True)
        sort.select_option("params_desc")
        expect(sort).to_have_value("params_desc")
        if width < 640:
            page.get_by_role("button", name=re.compile("高级筛选")).click()
        for name in ("仅看收藏", "仅看自定义"):
            button = page.get_by_role("button", name=re.compile("^" + name))
            button.click()
            expect(cards).to_have_count(1)
            expect(cards.first).to_have_attribute("title", CUSTOM)
            button.click()
        gpu = page.get_by_role("group", name="显卡档位", exact=True)
        t4 = gpu.get_by_role("button", name=re.compile("^T4"))
        t4.click()
        expect(cards).to_have_count(int(re.search(r"(\d+)\s*$", t4.inner_text())[1]))
        gpu.get_by_role("button", name=re.compile("^全部档位")).click()
        scenes = page.get_by_role("group", name="常用场景", exact=True)
        scenes.get_by_role("button", name="视觉与音画").click()
        expect(cards).to_have_count(sum(row["category"] in ("audio", "image", "video") for row in items))
        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"))


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
