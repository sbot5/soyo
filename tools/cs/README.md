# CS2 lineups and pro samples

## Lineups

[The index](lineups.json) covers 72 throws on eight maps. Use `map`, `to`
and `kind`, with `from` for a particular origin and `spawn` for a numbered
start. The first name in each slash-separated field is the display name.
The rest are search aliases. Keep the speed qualifier in `to`. Fast smokes
use numbered starts and slow ones use a fixed landmark. A missing spawn
never selects another number. Mirage window defaults to the trash can.
Ancient B doors defaults to CT spawn 3.

Run `uv run tools/cs/prepare.py` on the Mac before the first lookup and
after editing the index. It needs ffmpeg, curl and the macOS STHeiti font.
It downloads missing sources from [CS2Util](https://www.cs2util.com/zh),
caches JPEGs and builds the instructions into the first image. The second
image preserves the full pre-aim view. QQ receives the images directly.
The text returned to the model includes the same instructions and guide
URL. Lookups run offline with Python 3.9+. Keep all media in the ignored
`assets/` directory.

Each `guide` is relative to `https://www.cs2util.com/zh/`. The `stand`,
`aim` and optional `detail` sources are relative to
`https://assets.cs2util.com/`. A `#t=` fragment selects a video frame in
seconds. The optional `inset` key selects the lower-left replay view in
a 1080p clip. Verify each frame against the demonstration before changing
`position`, `target` or `action`. Ancient doors and elbow share the same
CT spawn coordinates and position images. For doors the second close-up
shows the last view before jump. Timings are approximate intervals from W
to jump on the key overlay. Ancient T window spawns 2 and 5 require a
mouse adjustment before moving. The Cache truck flash follows the jump
visible in the clip despite the guide's static throw tag.

## Pro samples

Grant `read:SOYO_CS/raw` to `cs` under [`grants` in `grants.json`](../../README.md#tool-grants).

Set `SOYO_CS` under `env` in the local `config.json` to the absolute path of
the `csout` directory containing `raw/de_<map>/*.json`. The tool reads one
map per request with Python 3.9+ and never writes to the dataset.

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
