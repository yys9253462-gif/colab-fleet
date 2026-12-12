"""用本地合成回执验证抢卡面板的布局、导航、排序与模式切换。"""

import re
import sys
import unittest
from datetime import datetime, timedelta, timezone
from urllib.parse import urlsplit

from playwright.sync_api import expect

from browser_simulation import login, simulation


def sample():
    now = datetime.now(timezone.utc).replace(microsecond=0)

    def stamp(seconds):
        return (now - timedelta(seconds=seconds)).isoformat()

    accounts = [
        dict(id=f"acct{i}", alias=f"A{i}", status="active", active_gpu_count=int(i in (2, 6)),
             role="compute", cli_managed=True, cli_web_oauth=False, cu_balance_reported=True, cu_balance=balance)
        for i, balance in enumerate((194.1, 2046.1, 0, 385, 419.4, 845.65, 211.2), 1)
    ]
    regions = [
        dict(region_code=code, region_label=label, enabled_nodes=2, healthy_nodes=2,
             best_latency_ms=ms, colab_recommended=True)
        for code, label, ms in [("US", "美国", 146), ("JP", "日本", 82), ("SE", "瑞典", 174),
                                ("SG", "新加坡", 56), ("KR", "韩国", 103)]
    ]
    tasks = []
    for i, (gpu, account, rounds, duration) in enumerate([
        ("G4-Blackwell-96GB", "A6", 2, 106), ("A100-40GB", "A2", 11, 393)
    ]):
        start = 480 + i * 3900
        tasks.append(dict(id=f"race{i}", name="多区域并发抢卡" if not i else "主力推理",
                          status="succeeded", mode="simulation", gpu_priority=[gpu], account_ids=["acct"+account[1]],
                          region_codes=["JP", "US", "KR"], created_at=stamp(start), finished_at=stamp(start-duration),
                          attempts=rounds, winner_node_id=f"card-{i}", winner_gpu_type=gpu, winner_vram_gb=40 if i else 96,
                          logs=[]))
    messages = [
        ("task_started", "", "开始多区域并发抢卡，已选 3 个区域"),
        ("probe", "JP", "第 1 轮 · 账号 A6 正在申请 G4-Blackwell-96GB"),
        ("probe", "KR", "第 1 轮 · 账号 A7 正在申请 G4-Blackwell-96GB"),
        ("probe_empty", "US", "本轮暂无可用显卡，等待下一轮"),
        ("probe", "JP", "第 2 轮 · 账号 A6 正在申请 G4-Blackwell-96GB"),
        ("winner_locked", "JP", "第 2 轮抢卡成功，账号 A6 锁定 G4-Blackwell-96GB"),
    ]
    tasks[0]["logs"] = [dict(task_id="race0", seq=i+1, timestamp=stamp(480-i*21),
                             attempt=1 if i<4 else 2, type=kind, message=text, region=region)
                        for i, (kind, region, text) in enumerate(messages)]
    return {
        "/api/accounts": dict(mode="simulation", items=accounts),
        "/api/proxies/overview": dict(regions=regions),
        "/api/racer/tasks": dict(items=tasks, total=len(tasks), running_count=0, won_count=2),
        "/api/racer/presets": dict(items=[]),
    }


def fixture(page, origin, views):
    issues = []
    page.on("pageerror", lambda err: issues.append(type(err).__name__))
    page.on("console", lambda msg: issues.append(msg.type) if msg.type == "error" else None)

    def route(r):
        path = urlsplit(r.request.url).path
        if not r.request.url.startswith(origin + "/") or (
            r.request.method != "GET" and not (path == "/api/auth/stream-ticket" and r.request.method == "POST")
        ):
            issues.append(r.request.method)
            r.abort()
        elif path in views:
            r.fulfill(json=views[path])
        else:
            r.continue_()

    page.route("**/*", route)
    return issues


class RacerLayoutTest(unittest.TestCase):
    def test_mode_navigation_and_layout(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390, 375):
                with self.subTest(width=width):
                    context = login(browser, width, origin, password)
                    try:
                        page = context.new_page()
                        page.set_default_timeout(5000)
                        if width == 375:
                            page.add_init_script("localStorage.setItem('nexus_v2_font_scale','125')")
                        issues = fixture(page, origin, sample())
                        page.goto(origin + "/#/racer")
                        expect(page.get_by_role("button", name="启动并发抢卡", exact=True)).to_be_enabled()
                        overview = page.get_by_role("region", name="抢卡概览")
                        expect(overview).to_be_visible(timeout=1200)
                        expect(overview.locator(".metric-card")).to_have_count(4)
                        expect(overview).to_contain_text("G4-Blackwell-96GB")
                        expect(overview).to_contain_text("1,209.7")
                        expect(page.get_by_role("status", name="本次申请运行模式")).to_have_text("演练申请")
                        if width == 1440:
                            label = page.locator(".account-options .occupied").first
                            self.assertTrue(label.evaluate(
                                "el => el.clientHeight <= parseFloat(getComputedStyle(el).lineHeight)+1"
                            ), "已有显卡的数量不能单独换行")
                        if width == 390:
                            choices = page.locator(".account-options button")
                            heights = [choices.nth(i).bounding_box()["y"] for i in range(2)]
                            self.assertAlmostEqual(*heights, delta=1, msg="手机上并排比较两个账号")
                        page.get_by_role("button", name=re.compile("^轻快尝鲜")).click()
                        expect(page.get_by_role("button", name="移出队列")).to_have_count(2)
                        if width < 600:
                            jump = page.get_by_role("navigation", name="抢卡页内导航")
                            for name, target in (("实时日志", ".racer-terminal"), ("近期任务", ".race-history"),
                                                 ("抢卡配置", ".race-config")):
                                jump.get_by_role("button", name=name, exact=True).click()
                                expect(page.locator(target)).to_be_in_viewport()
                        nav = page.get_by_role("navigation", name="申请方式")
                        for name, label in (("单账号单次", "显卡型号"), ("0 CU · 尝试 T4", "零余额账号")):
                            nav.get_by_role("link", name=name, exact=True).click()
                            expect(page.get_by_label(label, exact=True)).to_be_visible()
                            self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth+1"))
                        nav.get_by_role("link", name="多区域抢卡", exact=True).click()
                        expect(page.get_by_role("button", name="移出队列")).to_have_count(2)
                        self.assertTrue(page.evaluate("document.documentElement.scrollWidth <= innerWidth+1"))
                        self.assertEqual(issues, [])
                    finally:
                        context.close()

    def test_drag_and_keyboard_priority(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            ctx = login(browser, 1624, origin, password)
            try:
                page = ctx.new_page()
                issues = fixture(page, origin, sample())
                page.goto(origin + "/#/racer")
                rows = page.locator(".priority-item")
                expect(rows).to_have_count(3, timeout=2500)
                expect(rows.first).to_contain_text("G4")
                rows.nth(2).scroll_into_view_if_needed()
                grip = rows.first.locator(".priority-grip")
                origin_box = grip.bounding_box()
                page.mouse.move(origin_box["x"] + 6, origin_box["y"] + 5)
                page.mouse.down()
                page.mouse.move(10, 10, steps=5)
                page.mouse.up()
                expect(rows.first).to_contain_text("G4")
                start, end = [rows.nth(i).locator(".priority-grip").bounding_box() for i in (0, 2)]
                page.mouse.move(start["x"]+8, start["y"]+8)
                page.mouse.down()
                try:
                    page.mouse.move(end["x"]+8, end["y"]+end["height"]*.75, steps=18)
                finally:
                    page.mouse.up()
                expect(rows.last).to_contain_text("G4")
                rows.last.get_by_role("button", name="上移优先级").press("Enter")
                expect(rows.nth(1)).to_contain_text("G4")
                self.assertEqual(issues, [])
            finally:
                ctx.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
