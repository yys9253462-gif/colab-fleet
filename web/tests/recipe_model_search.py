"""用本地演练程序验证配方搜索：python web/tests/recipe_model_search.py <程序>。"""

import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


class RecipeModelSearchTest(unittest.TestCase):
    def test_find_gpt_oss_recipe(self):
        queries = [
            "OpenAI gpt-oss-120B",
            "openai/gpt-oss-120b",
            "gpt-oss-120b",
            "### OpenAI gpt-oss-120B",
            "unsloth/gpt-oss-120b-GGUF",
        ]
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    page = context.new_page()
                    page.goto(origin + "/#/recipes")
                    search = page.get_by_placeholder("搜模型名、仓库、标签或显存（按 / 聚焦）...")
                    cards = page.locator("h3[title]")
                    empty = page.get_by_text("未找到匹配的开源模型配方", exact=True)
                    expect(cards.first).to_be_visible()
                    for query in queries:
                        with self.subTest(width=width, query=query):
                            # 先等待相反结果，避免把前一次搜索的卡片当成本次命中。
                            search.fill("no-such-publisher/gpt-oss-120b")
                            expect(empty).to_be_visible()
                            search.fill(query)
                            expect(cards).to_have_count(1, timeout=3000)
                            expect(cards.first).to_have_attribute("title", "OpenAI gpt-oss-120B（120B 开源巨模推理旗舰）")
                finally:
                    context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
