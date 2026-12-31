import json
import os
import re
import shutil
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent
ASSETS = ROOT / "assets"


def title(r):
    side = "双方" if r["side"] == "ANY" else r["side"]
    slot = f'{r["spawn"]}号位' if "spawn" in r else ""
    return f'{side} {r["from"].split("/")[0]}{slot} → {r["to"].split("/")[0]}{r["kind"]}'


def local(source):
    path, _, at = source.partition("#t=")
    return (ASSETS / path).with_suffix(f".{at}.jpg" if at else ".jpg")


def pictures(r):
    return ASSETS / "cards" / (r["guide"] + ".jpg"), local(r["aim"])


def illustrate(name, args):
    src = args.get("from", "").replace(" ", "").casefold()
    dst = args.get("to", "").replace(" ", "").casefold()
    slot = args.get("spawn")
    place = re.search(r"(\d+)号(?:出生)?位?$", src)
    if place:
        if slot is not None and slot != int(place[1]):
            sys.exit("出手点和出生位编号不一致")
        slot = int(place[1])
        src = src[:place.start()]
    kind = args.get("kind")
    suffix = re.search(r"([烟闪雷火])$", dst)
    if suffix:
        kind = kind or suffix[1]
        dst = dst[:suffix.start()]
    speed = re.search(r"([快慢])速?$", dst)
    if speed:
        dst = dst[:speed.start()]

    rows = json.loads((ROOT / "lineups.json").read_text())
    found = [r for r in rows if r["map"] == name
             and (not kind or kind == r["kind"])
             and (not args.get("side") or r["side"] in ("ANY", args["side"]))
             and (not src or src in r["from"].casefold().split("/"))
             and (not dst or dst in r["to"].casefold().split("/"))]
    if speed:
        found = [r for r in found if ("spawn" in r) == (speed[1] == "快")]
        if not found:
            print("没有这个快慢类型的图解，请核对出手点和落点。")
            return True
    if slot is not None:
        found = [r for r in found if r.get("spawn") == slot]
        if not found:
            print("没有这个出生位的图解，不要套用别的出生位。")
            return True
    if not found:
        print("图库未收录该组合。职业样本只供参考，不能当作瞄点教程。")
        return False

    options = list(dict.fromkeys(r["to"].split("/")[0] + r["kind"] for r in found))
    if not dst or len(options) > 1:
        print("有图解的落点和道具：" + "、".join(options) + "。用 to 指定落点，kind 指定道具。")
        return bool(dst or slot)

    r = next((v for v in found if "spawn" not in v), found[0])
    card, aim = pictures(r)
    url = "https://www.cs2util.com/zh/" + r["guide"]
    if not card.is_file() or not aim.is_file():
        sys.exit("本地图解不全，请运行 prepare.py 准备图片。教程 " + url)
    out = Path(os.environ["SOYO_OUT"])
    shutil.copyfile(card, out / "0-stand.jpg")
    shutil.copyfile(aim, out / "1-aim.jpg")
    print(f'{title(r)}。身位：{r["position"]}。瞄点：{r["target"]}。投法：{r["action"]}。')
    print("第一张是站位和操作，第二张是完整预瞄图。")
    slots = sorted({v["spawn"] for v in found if "spawn" in v})
    if slot is None and "spawn" in r and len(slots) > 1:
        print("图只适用于上述站位。已收录出生位 " + "、".join(map(str, slots)) + "，按实际编号选图。")
    print("图源及演示 " + url)
    return True
