"""从网上的视频里均匀取九张画面，只给她自己看。bili 和 douyin 共用。"""
import os
import subprocess
import sys
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from time import monotonic


def grab(source, deadline):
    still = None
    # 一张超过 10000 字节她就看不到了，太大就压得更狠一点。
    for quality in ("5", "10", "20", "31"):
        remaining = deadline - monotonic()
        if remaining <= 0:
            return None
        cmd = ["ffmpeg", "-v", "error", *source, "-frames:v", "1", "-vf",
               "scale=320:320:force_original_aspect_ratio=decrease:out_range=full",
               "-pix_fmt", "yuv420p", "-color_range:v", "pc", "-q:v", quality, "-f", "mjpeg", "-"]
        try:
            result = subprocess.run(cmd, input=still, capture_output=True, timeout=min(9, remaining))
        except subprocess.TimeoutExpired:
            return None
        still = result.stdout
        if result.returncode or not still.startswith(b"\xff\xd8") or not still.endswith(b"\xff\xd9"):
            return None
        if len(still) <= 10000:
            return still
        source = ["-f", "mjpeg", "-i", "-"]


def look(url, seconds, agent, referer=""):
    times = [seconds * (i + 0.5) / 9 for i in range(9)]
    deadline = monotonic() + 20
    source = ["-user_agent", agent, "-referer", referer]
    with ThreadPoolExecutor(3) as pool:
        stills = pool.map(lambda t: grab([*source, "-ss", f"{t:.2f}", "-i", url], deadline), times)
        # 视频站偶尔会掉一两张，拿到几张算几张。
        got = [(t, still) for t, still in zip(times, stills) if still]
    if not got:
        raise ValueError("一张画面都没拿到")
    if len(got) < len(times):
        print(f"视频画面只拿到 {len(got)}/{len(times)} 张", file=sys.stderr)
    for i, (_, still) in enumerate(got):
        (Path(os.environ["SOYO_SEE"]) / f"{i}.jpg").write_bytes(still)
    return "附图是视频画面，依次是第" + "、".join(f"{t:.0f}" for t, _ in got) + "秒"
