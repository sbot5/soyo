# /// script
# dependencies = ["playwright"]
# ///
import base64
import html
import importlib.util
import shutil
import subprocess
import sys
from pathlib import Path


TEMPLATE = """<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta http-equiv="Content-Security-Policy"
 content="default-src 'none'; img-src data:; style-src 'unsafe-inline'; base-uri 'none'">
<style>
body {{ margin:0; background:{bg}; font-family:-apple-system,BlinkMacSystemFont,
       "Helvetica Neue","PingFang SC",Arial,sans-serif }}
#card {{ position:relative; width:{width}px; height:{height}px; overflow:hidden }}
#card > * {{ position:absolute; white-space:pre; overflow:hidden;
             text-overflow:ellipsis; object-fit:cover }}
</style></head><body><main id="card">{body}</main></body></html>"""


def document(card):
    from card import BG
    parts = []
    for b in card.blocks:
        pos = f"left:{b.x}px;top:{b.y}px;width:{b.w}px;height:{b.h}px;"
        if b.size:
            style = (f"color:{b.color};font-size:{b.size}px;line-height:{b.h}px;"
                     f"font-weight:{700 if b.bold else 400};"
                     f"text-align:{'center' if b.center else 'left'}")
            parts.append(f'<div style="{pos}{style}">{html.escape(b.text, quote=True)}</div>')
        elif b.photo:
            kind = "png" if b.photo.startswith(b"\x89PNG") else "jpeg"
            data = base64.b64encode(b.photo).decode("ascii")
            parts.append(f'<img style="{pos}border-radius:50%;background:{BG}" '
                         f'src="data:image/{kind};base64,{data}">')
        else:
            parts.append(f'<div style="{pos}background:{b.color};border-radius:{b.radius}px"></div>')
    return TEMPLATE.format(bg=BG, width=card.width, height=card.height, body="".join(parts))


def screenshot(markup):
    from playwright.sync_api import Error, sync_playwright
    try:
        with sync_playwright() as playwright:
            browser = playwright.chromium.launch(timeout=12000)
            try:
                context = browser.new_context(
                    viewport={"width": 800, "height": 1000}, device_scale_factor=2,
                    offline=True, java_script_enabled=False, service_workers="block")
                context.route("**/*", lambda route: route.abort())
                page = context.new_page()
                page.set_default_timeout(8000)
                page.set_content(markup, wait_until="load")
                return page.locator("#card").screenshot(type="png")
            finally:
                browser.close()
    except Error as exc:
        raise RuntimeError("Playwright 渲染失败") from exc


def render(card):
    markup = document(card)
    try:
        if importlib.util.find_spec("playwright"):
            return screenshot(markup)
        if shutil.which("uv"):
            result = subprocess.run(
                ["uv", "run", "--offline", "--no-project", "--no-python-downloads",
                 "--script", str(Path(__file__).resolve())],
                input=markup.encode(), stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                timeout=30, check=True)
            if result.stdout.startswith(b"\x89PNG\r\n\x1a\n"):
                return result.stdout
    except (ImportError, OSError, RuntimeError, subprocess.SubprocessError):
        pass
    # The network-only macOS sandbox may have neither uv nor Chromium.
    if sys.platform == "darwin":
        from native import draw
        return draw(card)
    raise RuntimeError("无法使用 Playwright")


if __name__ == "__main__":
    sys.stdout.buffer.write(screenshot(sys.stdin.buffer.read().decode()))
