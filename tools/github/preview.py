import html
import os
import re
import sys
from http.client import HTTPSConnection, HTTPException
from pathlib import Path
from urllib.parse import urlsplit

from card import make_card
from render import render


COLORS = {
    "C": "#9099a4", "C#": "#45b84b", "C++": "#f34b7d", "CSS": "#a371f7",
    "Dart": "#00b4ab", "Go": "#00add8", "HTML": "#e34c26", "Java": "#d58c27",
    "JavaScript": "#f1e05a", "Kotlin": "#a97bff", "PHP": "#8993be",
    "Python": "#4584b6", "Ruby": "#e05252", "Rust": "#dea584",
    "Shell": "#89e051", "Swift": "#f05138", "TypeScript": "#3178c6",
    "Vue": "#41b883",
}


def languages(data, primary):
    if not isinstance(data, dict):
        data = {}
    sizes = [(name, count) for name, count in data.items()
             if name and type(count) is int and count > 0]
    sizes.sort(key=lambda item: -item[1])
    if not sizes:
        label = primary + " · 主语言" if primary else "语言未知"
        return [(COLORS.get(primary, "#8b949e"), label, 1)]
    total = sum(count for _, count in sizes)
    if len(sizes) > 6:
        sizes[5:] = [("其他", sum(count for _, count in sizes[5:]))]
    palette = ["#79c0ff", "#d2a8ff", "#ffa657", "#7ee787", "#ff7b72", "#b1bac4"]
    result = []
    for i, (name, count) in enumerate(sizes):
        share = count / total
        percent = f"{share:.1%}" if share >= 0.001 else "<0.1%"
        result.append((COLORS.get(name, palette[i]), f"{name} {percent}", share))
    return result


def readme_excerpt(raw):
    if not raw or b"\0" in raw:
        return ""
    source = raw.decode("utf-8-sig", errors="ignore")
    source = re.sub(r"<!--.*?(?:-->|$)", "", source, flags=re.S)
    source = re.sub(r"<[^>]*>", " ", source)
    lines = []
    fence = None
    for line in source.splitlines():
        line = line.strip()
        if line.startswith(("```", "~~~")):
            fence = None if fence == line[:3] else line[:3]
            continue
        if fence or line.startswith(("#", "|", "[!", "![", "http", "[//]")):
            continue
        line = re.sub(r"!\[[^\]]*\]\([^)]*\)", "", line)
        line = re.sub(r"\[([^\]]*)\]\([^)]*\)", r"\1", line)
        line = re.sub(r"[`*_~]+", "", line).strip()
        if len(line) >= 12 and any(c.isalpha() for c in line):
            lines.append(line)
        elif lines and not line:
            break
    return " ".join(html.unescape(" ".join(lines)).split())[:320]


def avatar(url):
    if not isinstance(url, str):
        return None
    host = "avatars.githubusercontent.com"
    conn = HTTPSConnection(host, timeout=5)
    try:
        parts = urlsplit(url)
        if parts.scheme != "https" or parts.netloc != host or not parts.path.startswith("/"):
            return None
        conn.request("GET", parts.path + "?s=160", headers={"User-Agent": "soyo"})
        res = conn.getresponse()
        if res.status != 200:
            return None
        data = res.read(512 * 1024 + 1)
        if len(data) <= 512 * 1024 and data.startswith((b"\x89PNG\r\n\x1a\n", b"\xff\xd8\xff")):
            return data
    except (OSError, HTTPException, ValueError, TypeError):
        return None
    finally:
        conn.close()


def preview(repo, get):
    info = get(repo)
    if info.get("private"):
        sys.exit("找不到公开仓库")
    primary = info.get("language")
    stats = languages(get(repo + "/languages", optional=True), primary)
    excerpt = readme_excerpt(get(repo + "/readme", optional=True, raw=True))
    photo = avatar((info.get("owner") or {}).get("avatar_url"))
    card = make_card(info, stats, excerpt, photo)
    try:
        png = render(card)
    except (OSError, RuntimeError, ImportError, AttributeError, ValueError):
        sys.exit("无法渲染 GitHub 仓库预览图片")
    if not png.startswith(b"\x89PNG\r\n\x1a\n"):
        sys.exit("仓库预览渲染未返回 PNG 图片")
    if len(png) > 8 * 1024 * 1024:
        sys.exit("仓库预览图片过大")
    try:
        (Path(os.environ["SOYO_OUT"]) / "github.png").write_bytes(png)
    except (OSError, KeyError):
        sys.exit("无法保存 GitHub 仓库预览图片")
    print(f'{info["full_name"]} · {primary or "语言未知"} · '
          f'Star {info["stargazers_count"]} · Fork {info["forks_count"]}')
    print((info.get("description") or "无简介")[:240])
    print(info["html_url"])
