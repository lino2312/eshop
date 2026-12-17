#!/usr/bin/env python3
"""用 DrissionPage 拉起 Chrome、等人机，再把调试端口交给 Go 接管。

对齐旧版 rush_buy.py。机房 IP 下 Turnstile 不会静默放行，等待期会系统级点击 + Drission 点选。
"""
from __future__ import annotations

import argparse
import json
import platform
import subprocess
import sys
import time
import urllib.request


def log(msg: str) -> None:
    print(msg, file=sys.stderr, flush=True)


def public_ip() -> str:
    try:
        with urllib.request.urlopen("https://api.ipify.org", timeout=4) as r:
            return (r.read() or b"").decode().strip()
    except Exception:
        return ""


def past_cf(tab) -> bool:
    try:
        title = (tab.title or "").lower()
    except Exception:
        title = ""
    if "just a moment" in title or "请稍候" in title or "請稍候" in title:
        return False
    try:
        url = tab.url or ""
    except Exception:
        url = ""
    if "eshop.hkcsl.com" not in url:
        return False
    try:
        body = tab("tag:body").text or ""
        return len(body.strip()) > 50
    except Exception:
        return True


def os_click_turnstile(wx: int, wy: int, ww: int, wh: int) -> str:
    if platform.system() != "Darwin":
        return "skip-non-mac"
    offsets = [
        (110, 280), (120, 310), (130, 340), (150, 300),
        (100, 380), (ww // 2, 320), (140, 420),
    ]
    pts = ", ".join(f"{{{wx + x}, {wy + y}}}" for x, y in offsets)
    script = f"""
tell application "Google Chrome" to activate
delay 0.2
tell application "System Events"
  tell process "Google Chrome"
    set frontmost to true
  end tell
  set pts to {{{pts}}}
  repeat with p in pts
    click at p
    delay 0.3
  end repeat
end tell
return "ok"
"""
    try:
        out = subprocess.run(
            ["osascript", "-e", script],
            capture_output=True, text=True, timeout=15,
        )
        if out.returncode != 0:
            err = (out.stderr or out.stdout or "").strip()
            return f"fail:{err[:160]}"
        return "ok"
    except Exception as e:
        return f"fail:{e}"


def try_drission_click(tab) -> str:
    selectors = [
        "tag:div@id=cf-turnstile",
        "css:#cf-turnstile",
        "css:.cf-turnstile",
        "css:iframe[src*='challenges.cloudflare.com']",
        "tag:iframe@src:challenges.cloudflare.com",
        "css:#challenge-stage",
        "css:input[type=checkbox]",
    ]
    for sel in selectors:
        try:
            el = tab.ele(sel, timeout=0.6)
            if not el:
                continue
            try:
                el.click(by_js=False)
            except Exception:
                try:
                    el.click(by_js=True)
                except Exception:
                    continue
            return f"clicked:{sel}"
        except Exception:
            continue
    try:
        for fr in tab.get_frames():
            for sel in ("css:input[type=checkbox]", "css:.mark", "css:label", "css:body"):
                try:
                    el = fr.ele(sel, timeout=0.4)
                    if el:
                        el.click(by_js=False)
                        return f"frame-clicked:{sel}"
                except Exception:
                    continue
    except Exception:
        pass
    return "no-target"


def wait_cf(tab, timeout: float, wx: int, wy: int, ww: int, wh: int, interval: float = 2.0) -> bool:
    deadline = time.time() + timeout
    n = 0
    clicks = 0
    next_os = time.time() + 3
    next_dp = time.time() + 5
    while time.time() < deadline:
        n += 1
        if past_cf(tab):
            log(f"✅ Cloudflare 已通过（DrissionPage，第 {n} 次）")
            return True
        if n == 1 or n % 5 == 0:
            try:
                t = tab.title or ""
            except Exception:
                t = "?"
            log(f"⏳ Cloudflare 等待中… 第 {n} 次 标题={t!r}")

        now = time.time()
        if now >= next_os and clicks < 12:
            clicks += 1
            r = os_click_turnstile(wx, wy, ww, wh)
            log(f"🖱️ 系统级点击人机 #{clicks}: {r}")
            low = r.lower()
            if r.startswith("fail:") and ("1002" in r or "不允许" in r or "not allowed" in low):
                log("⚠️ 请到 系统设置→隐私与安全性→辅助功能，允许「终端」和「Python」")
            next_os = now + 5
            if past_cf(tab):
                return True

        if now >= next_dp and clicks <= 12:
            r = try_drission_click(tab)
            log(f"🎯 Drission 点击尝试: {r}")
            next_dp = now + 6
            if past_cf(tab):
                return True

        time.sleep(interval)
    return False


def build_options(args: argparse.Namespace):
    from DrissionPage import ChromiumOptions

    co = ChromiumOptions()
    co.set_load_mode("none")
    co.headless(False)
    co.set_user_data_path(args.user_data_dir)
    co.set_local_port(args.port)
    if args.proxy:
        co.set_proxy(args.proxy)
    try:
        co.set_pref("profile.default_content_setting_values", {
            "notifications": 2,
            "geolocation": 2,
        })
    except Exception:
        pass
    for a in (
        "--disable-dev-shm-usage",
        "--no-first-run",
        "--no-default-browser-check",
        "--disable-default-apps",
        "--disable-popup-blocking",
        "--disable-sync",
        "--password-store=basic",
        "--use-mock-keychain",
        "--disable-features=TranslateUI",
    ):
        co.set_argument(a)
    co.set_argument(f"--window-position={args.window_x},{args.window_y}")
    co.set_argument(f"--window-size={args.window_w},{args.window_h}")
    return co


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, required=True)
    ap.add_argument("--user-data-dir", required=True)
    ap.add_argument("--url", required=True)
    ap.add_argument("--proxy", default="")
    ap.add_argument("--window-x", type=int, default=0)
    ap.add_argument("--window-y", type=int, default=0)
    ap.add_argument("--window-w", type=int, default=900)
    ap.add_argument("--window-h", type=int, default=800)
    ap.add_argument("--cf-timeout", type=float, default=180)
    args = ap.parse_args()

    try:
        from DrissionPage import Chromium
    except ImportError as e:
        print(json.dumps({"ok": False, "error": f"缺少 DrissionPage: {e}"}), flush=True)
        return 2

    ip = public_ip()
    if ip:
        log(f"🌐 当前出口 IP: {ip}")
        if ip.startswith(("13.", "52.", "54.", "3.", "18.", "34.", "35.")):
            log("⚠️ 出口像云厂商 IP（常见于 Clash 节点）：很难静默过人机，将自动点击；更稳是关代理或换香港住宅 IP")

    co = build_options(args)
    log(f"🚀 DrissionPage 启动 Chrome port={args.port} url={args.url}")
    try:
        browser = Chromium(co)
        tab = browser.latest_tab
        tab.set.window.size(args.window_w, args.window_h)
        try:
            tab.set.window.location(args.window_x, args.window_y)
        except Exception:
            pass
        tab.get(args.url)
    except Exception as e:
        print(json.dumps({"ok": False, "error": f"启动失败: {e}"}), flush=True)
        return 1

    if not wait_cf(tab, args.cf_timeout, args.window_x, args.window_y, args.window_w, args.window_h):
        print(json.dumps({"ok": False, "error": "Cloudflare 验证超时"}), flush=True)
        try:
            browser.quit()
        except Exception:
            pass
        return 1

    try:
        title, url = tab.title or "", tab.url or ""
    except Exception:
        title, url = "", ""
    print(json.dumps({"ok": True, "port": args.port, "title": title, "url": url}, ensure_ascii=False), flush=True)
    log("🤝 已就绪，等待 Go 接管")

    try:
        for line in sys.stdin:
            if line.strip().lower() in ("quit", "exit", "q"):
                break
    except Exception:
        pass
    try:
        browser.quit()
    except Exception:
        pass
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
