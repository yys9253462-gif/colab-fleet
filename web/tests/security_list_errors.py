"""用已内嵌前端的演练程序运行：python web/tests/security_list_errors.py <程序路径>。"""

import re
import sys
import unittest

from playwright.sync_api import expect

from browser_simulation import login, simulation


def check_list(page, origin, target):
    endpoint = "/api/auth/" + target
    sessions = target == "sessions"
    peer_url = origin + "/api/auth/" + ("lockouts" if sessions else "sessions")
    peer_reads = []
    state = "error"
    diagnostics = []
    page.on("request", lambda req: peer_reads.append(req.method) if req.url == peer_url else None)
    page.on("pageerror", lambda _: diagnostics.append("脚本错误"))
    page.on("console", lambda msg: diagnostics.append("控制台错误") if msg.type == "error"
            and not (msg.text.startswith("Failed to load resource") and "503" in msg.text) else None)

    def list_route(route):
        if route.request.method != "GET":
            return route.continue_()
        if state == "error":
            route.fulfill(status=503, json={"detail": "本地演练列表暂时不可用"})
        elif sessions:
            route.continue_()
        else:
            items = [] if state == "empty" else [{
                "masked_source": "本地演练来源", "is_locked": True,
                "failed_attempts": 10, "retry_after_seconds": 30,
            }]
            route.fulfill(json={"items": items, "window_seconds": 300, "max_attempts": 10})

    page.route(origin + endpoint, list_route)
    with page.expect_response(lambda r: r.url == origin + endpoint and r.status == 503):
        page.goto(origin + "/#/settings?tab=security")
    session_panel = page.locator("section").filter(has=page.get_by_role("heading", name="活跃管理会话"))
    lock_panel = page.locator("section").filter(has=page.get_by_role("heading", name="登录防爆破锁定监控"))
    panel, peer = (session_panel, lock_panel) if sessions else (lock_panel, session_panel)
    alert = panel.get_by_role("alert")
    green_empty = lock_panel.get_by_text(re.compile(r"当前统计窗口.*(未发现|没有)"))
    false_empty = session_panel.get_by_text("0 台设备", exact=True) if sessions else green_empty
    last_data = (panel.get_by_text("当前本机", exact=True).filter(visible=True)
                 if sessions else panel.get_by_text("本地演练来源", exact=True))

    try:
        expect(alert).to_be_visible(timeout=5000)
    except AssertionError:
        if false_empty.is_visible():
            raise AssertionError("503 后把未知状态显示成了零设备或绿色空态") from None
        raise
    assert not false_empty.is_visible(), "503 后把未知状态显示成了零设备或绿色空态"
    expect(alert).to_contain_text("本地演练列表暂时不可用")
    expect(peer.get_by_role("alert")).to_have_count(0)
    peer_data = green_empty if sessions else peer.get_by_text("当前本机", exact=True).filter(visible=True)
    expect(peer_data).to_be_visible()

    def click_response(button, status):
        with page.expect_response(lambda r: r.url == origin + endpoint and r.status == status):
            button.click()

    retry = alert.get_by_role("button", name="立即重试")
    refresh = panel.get_by_role("button", name="刷新", exact=True)
    state = "success"
    peer_count = len(peer_reads)
    click_response(retry, 200)
    expect(alert).to_have_count(0)
    expect(last_data).to_be_visible()
    assert len(peer_reads) == peer_count, "重试一项时重复读取了另一列表"

    state = "error"
    click_response(refresh, 503)
    expect(alert).to_contain_text("上次", timeout=10000)
    expect(last_data).to_be_visible()
    expect(peer.get_by_role("alert")).to_have_count(0)
    assert page.evaluate("document.documentElement.scrollWidth <= innerWidth"), "页面横向溢出"

    state = "success" if sessions else "empty"
    click_response(retry, 200)
    expect(alert).to_have_count(0)
    if sessions:
        expect(last_data).to_be_visible()
    else:
        expect(green_empty).to_be_visible()
        state = "error"
        click_response(refresh, 503)
        expect(alert).to_be_visible(timeout=10000)
        expect(green_empty).to_have_count(0)
    assert not diagnostics, "意外的浏览器错误：" + "、".join(diagnostics)


class SecurityListsBrowserTest(unittest.TestCase):
    def test_read_retry_and_stale_data(self):
        with simulation(BINARY) as (origin, password, browser, *_):
            for width in (1440, 390):
                context = login(browser, width, origin, password)
                try:
                    for target in ("sessions", "lockouts"):
                        with self.subTest(width=width, target=target):
                            page = context.new_page()
                            try:
                                check_list(page, origin, target)
                            finally:
                                page.close()
                finally:
                    context.close()


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
