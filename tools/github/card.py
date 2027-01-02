"""Shared geometry in CSS pixels for the browser and macOS renderers."""
import re
import unicodedata
from dataclasses import dataclass


BG, PANEL, BORDER = "#0d1117", "#161b22", "#30363d"
FG, MUTED, BLUE = "#f0f6fc", "#adb8c5", "#79c0ff"


@dataclass
class Block:
    x: int
    y: int
    w: int
    h: int
    color: str
    radius: int = 0
    text: str = ""
    size: int = 0
    bold: bool = False
    center: bool = False
    photo: bytes = b""


def width(text, size):
    units = 0
    for c in text:
        if unicodedata.east_asian_width(c) in ("F", "W"):
            units += 1
        elif c in " iljtfrI.,:;!'|":
            units += .35
        elif c in "MW@%mw":
            units += .93
        else:
            units += .72 if c.isupper() else .61
    return round(units * size)


def lines(text, size, available, limit):
    result, line = [], ""
    for token in re.findall(r"[a-zA-Z0-9_]+|.", " ".join(text.split())):
        parts = token if width(token, size) > available else [token]
        for part in parts:
            if width(line + part, size) > available:
                result.append(line.rstrip())
                if len(result) == limit:
                    result[-1] = result[-1][:-2].rstrip() + "…"
                    return result
                line = ""
            line = (line + part).lstrip()
    if line:
        result.append(line)
    return result


class Card:
    width = 800

    def __init__(self):
        self.blocks = []

    def box(self, x, y, w, h, color, radius=0, photo=None):
        self.blocks.append(Block(x, y, w, h, color, radius, photo=photo))

    def label(self, x, y, w, h, text, size, color=FG, bold=False, center=False):
        self.blocks.append(Block(x, y, w, h, color, text=str(text), size=size,
                                 bold=bold, center=center))

    def paragraph(self, x, y, w, text, size, step, limit, color=FG, bold=False):
        for line in lines(text, size, w, limit):
            self.label(x, y, w, step, line, size, color, bold)
            y += step
        return y


def make_card(info, stats, excerpt, photo):
    card = Card()
    owner, name = info["full_name"].split("/", 1)
    card.box(36, 36, 80, 80, "#163352", 40)
    card.label(36, 36, 80, 80, owner[:1].upper(), 38, BLUE, True, True)
    if photo:
        card.box(36, 36, 80, 80, BG, 40, photo)
    card.label(136, 36, 628, 30, owner + " /", 23, MUTED)
    y = card.paragraph(136, 68, 628, name, 34, 46, 3, FG, True)
    description = (info.get("description") or "无简介")[:300]
    y = card.paragraph(36, y + 22, 728, description, 23, 34, 4) + 26

    license_info = info.get("license") or {}
    license_id = license_info.get("spdx_id")
    if not license_id or license_id == "NOASSERTION":
        license_id = license_info.get("name") or "未标注"
    metrics = [("Star", info["stargazers_count"]), ("Fork", info["forks_count"]),
               ("Open Issues", info["open_issues_count"]), ("License", license_id)]
    card.box(36, y, 728, 104, PANEL, 16)
    for i, (key, value) in enumerate(metrics):
        x = 36 + 182 * i
        if i:
            card.box(x, y + 20, 1, 64, BORDER)
        card.label(x, y + 14, 182, 30, key, 19, MUTED, center=True)
        size = 28 if width(str(value), 28) <= 164 else 19
        card.label(x + 6, y + 45, 170, 42, value, size, "#eac54f" if i == 0 else FG, True, True)
    y += 104

    topics = info.get("topics") or []
    if topics:
        x, row = 36, 0
        y += 22
        for topic in topics:
            w = min(728, width(topic, 19) + 32)
            if x + w > 764:
                if row == 1:
                    break
                x, y, row = 36, y + 46, 1
            card.box(x, y, w, 38, "#112a45", 19)
            card.label(x + 8, y, w - 16, 38, topic, 19, BLUE, center=True)
            x += w + 10
        y += 38

    x, y, share = 36, y + 30, 0
    for color, _, fraction in stats:
        share += fraction
        end = 36 + round(728 * share)
        if end > x:
            card.box(x, y, end - x, 14, color, 2)
        x = end
    x, y = 36, y + 24
    for color, label, _ in stats:
        w = min(728, width(label, 19) + 34)
        if x + w > 764:
            x, y = 36, y + 34
        card.box(x, y + 10, 13, 13, color, 7)
        card.label(x + 22, y, w - 22, 32, label, 19)
        x += w + 20
    y += 32

    if excerpt:
        top = y + 26
        card.label(56, top, 708, 28, "README", 18, BLUE, True)
        y = card.paragraph(56, top + 34, 708, excerpt, 21, 32, 4, "#c9d1d9")
        card.box(36, top, 4, y - top, BORDER, 2)
    y += 26
    card.box(36, y, 728, 1, BORDER)
    card.label(36, y + 18, 300, 32, "GitHub", 21, FG, True)
    updated = (info.get("updated_at") or info.get("pushed_at") or "")[:10]
    if updated:
        card.label(532, y + 18, 232, 32, "最近更新  " + updated, 19, MUTED)
    card.height = y + 74
    return card
