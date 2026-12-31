"""从网上的视频里均匀取九张画面，只给她自己看。bili 和 douyin 共用。"""
import os
import subprocess
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path


def grab(source, still=None):
    # 一张超过 10000 字节她就看不到了，太大就压得更狠一点。
    for quality in ("5", "10", "20", "31"):
        cmd = ["ffmpeg", "-v", "error", *source, "-frames:v", "1", "-vf",
               "scale=320:320:force_original_aspect_ratio=decrease", "-q:v", quality, "-f", "mjpeg", "-"]
        still = subprocess.run(cmd, input=still, stdout=subprocess.PIPE, timeout=20).stdout
        if len(still) <= 10000:
            return still
        source = ["-f", "mjpeg", "-i", "-"]


def look(url, seconds, agent, referer=""):
    times = [seconds * (i + 0.5) / 9 for i in range(9)]
    with ThreadPoolExecutor(9) as pool:
        stills = pool.map(lambda t: grab(["-user_agent", agent, "-referer", referer, "-ss", f"{t:.2f}", "-i", url]), times)
        # 视频站偶尔会掉一两张，拿到几张算几张。
        got = [(t, still) for t, still in zip(times, stills) if still]
    if not got:
        raise ValueError("一张画面都没拿到")
    for i, (_, still) in enumerate(got):
        (Path(os.environ["SOYO_SEE"]) / f"{i}.jpg").write_bytes(still)
    return "附图是视频画面，依次是第" + "、".join(f"{t:.0f}" for t, _ in got) + "秒"
