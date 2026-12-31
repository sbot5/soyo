# /// script
# dependencies = ["pillow"]
# ///
import io
import json
import subprocess

from PIL import Image, ImageDraw, ImageFont

from lineups import ASSETS, ROOT, local, pictures, title


def photo(r, key):
    dest = local(r[key])
    if not dest.exists():
        path, _, at = r[key].partition("#t=")
        src = ASSETS / path
        data = src.read_bytes() if src.exists() else subprocess.check_output(
            ["curl", "-fsS", "https://assets.cs2util.com/" + path])
        if at:
            data = subprocess.check_output(["ffmpeg", "-v", "error", "-i", "pipe:0", "-ss", at,
                                            "-frames:v", "1", "-f", "image2pipe", "-vcodec", "png", "-"], input=data)
        dest.parent.mkdir(parents=True, exist_ok=True)
        Image.open(io.BytesIO(data)).convert("RGB").save(dest, quality=95, subsampling=0)
    image = Image.open(dest)
    if r.get("inset") == key:
        return image.crop((36, 672, 636, 1008))
    return image


def center(image, height):
    x, y = image.width // 2, image.height // 2
    return image.crop((x - 240, y - height // 2, x + 240, y + height // 2))


def prepare(r):
    aim = photo(r, "aim")
    stand = photo(r, "stand")

    # QQ receives only the image parts. Keep the instructions on the first one.
    card = Image.new("RGB", (1440, 900), "#101c29")
    draw = ImageDraw.Draw(card)
    font = "/System/Library/Fonts/STHeiti Medium.ttc"
    draw.text((32, 18), title(r), font=ImageFont.truetype(font, 48), fill="white")
    draw.text((1140, 28), "CS2Util.com", font=ImageFont.truetype(font, 36), fill="#95b2cb")
    card.paste(stand.resize((960, 540), Image.Resampling.LANCZOS), (0, 90))
    h = 270 if "detail" in r else 540
    card.paste(center(aim, h), (960, 90))
    if "detail" in r:
        card.paste(center(photo(r, "detail"), h), (960, 360))
        draw.text((976, 372), r["label"], font=ImageFont.truetype(font, 30), stroke_width=2, stroke_fill="black")

    for y, label, key in [(658, "身位", "position"), (738, "预瞄", "target"), (818, "投法", "action")]:
        draw.text((32, y), label, font=ImageFont.truetype(font, 44), fill="#69ead0")
        size = min(44, 1260 // len(r[key]))
        draw.text((152, y), r[key], font=ImageFont.truetype(font, size), fill="white")
    dest, _ = pictures(r)
    dest.parent.mkdir(parents=True, exist_ok=True)
    card.save(dest, quality=95, subsampling=0)


if __name__ == "__main__":
    for row in json.loads((ROOT / "lineups.json").read_text()):
        print(title(row), flush=True)
        prepare(row)
