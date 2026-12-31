import json
import os
import re
import shutil
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent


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
    suffix = re.search(r"(?:快(?:速)?)?([烟闪雷火])$", dst)
    if suffix:
        kind = kind or suffix[1]
        dst = dst[:suffix.start()]

    rows = json.loads((ROOT / "lineups.json").read_text())
    found = [r for r in rows if r["map"] == name
             and (not kind or kind == r["kind"])
             and (not args.get("side") or r["side"] in ("ANY", args["side"]))
             and (not src or src in r["from"].casefold().split("/"))
             and (not dst or dst in r["to"].casefold().split("/"))]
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

    fast = "快" in args["to"]
    r = next((v for v in found if ("spawn" in v) == fast), found[0])
    images = [field for field in ("stand", "aim") if field in r]
    for i, field in enumerate(images):
        source = (ROOT / "assets" / r[field]).with_suffix(".jpg")
        if not source.is_file():
            sys.exit("本地缺少这套图，教程 https://www.cs2util.com/zh/" + r["guide"])
        shutil.copyfile(source, Path(os.environ["SOYO_OUT"]) / f"{i}-{field}.jpg")
    side = r["side"] if r["side"] != "ANY" else "双方"
    origin = r["from"].split("/")[0]
    if "spawn" in r:
        origin += f'{r["spawn"]}号位'
    print(f'{side} {origin} → {options[0]}。')
    print(("第一张是站位，第二张是瞄点。" if "stand" in r else "图中是瞄点。") + "看图中心的准星，" + r["action"] + "。")
    slots = sorted({v["spawn"] for v in found if "spawn" in v})
    if slot is None and slots:
        print("图只适用于上述站位。已收录出生位 " + "、".join(map(str, slots)) + "，按实际编号选图。")
    print("图源及演示 https://www.cs2util.com/zh/" + r["guide"])
    return True
