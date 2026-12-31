# CS2 lineups and pro samples

## Lineups

[The index](lineups.json) lists 70 throws on eight maps. The first name in
each slash-separated field is the display name. The rest are search aliases.
Use `map`, `to` and `kind` to request a throw. Add `spawn` for a specific
spawn number. With no number, Ancient B doors uses CT spawn 3 as its example.
A map query lists the available targets alongside the pro overview.

The [CS2Util](https://www.cs2util.com/zh) tutorial for each entry is at
`https://www.cs2util.com/zh/<guide>`. The `aim` and optional `stand` paths
are relative to `https://assets.cs2util.com/`. For Ancient CT spawns, the
doors and elbow guides share the same starting coordinates and position
images. Each throw has its own aim image.

Keep third-party images local. Store each image in `assets/` under its
original relative path with the extension changed to `.jpg`. Convert at
the original resolution to preserve the crosshair. For example, from this
directory with a local copy of the original image:

```sh
path=ancient/smoke/b-site/doors-smoke-from-ct-spawn-c-lineup
mkdir -p "assets/$(dirname "$path")"
ffmpeg -i "$path.webp" -frames:v 1 -q:v 2 -pix_fmt yuvj444p "assets/$path.jpg"
```

The position image, when available, goes to the chat first, followed by
the aim image. The tool reports the action and the tutorial URL. A missing
spawn never selects a different spawn's images.

## Pro samples

Set `SOYO_CS` to the local `csout` directory containing `raw/de_<map>/*.json`.
Use an absolute path in the local environment. The tool reads one map per
request with Python 3.9+ and never writes to the dataset.

Input is the existing JSON export of Anirudhh Ramesh's
[CounterStrike-25K](https://huggingface.co/datasets/ArnieRamesh/CounterStrike-Dataset)
([CC BY-NC 4.0](https://creativecommons.org/licenses/by-nc/4.0/)). Keep the export
outside this repository and use it only for noncommercial purposes.

Each file contains an HLTV URL, rounds, throws and a 64-unit position grid.
Rounds with no throws still contribute wins, plants and opening positions.
Plants and throws outside round time are excluded. Positions at 20 seconds
count surviving players. Landing labels use the most frequent place in the
event cell or a nearby occupied cell. A route groups throws by team, type
and both regions. Its example has the lowest recorded horizontal speed.
Foot position, key estimates and event coordinates come from the export.
Use the match URL, zero-based round, player slot and time to check the demo.
