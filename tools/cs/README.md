# CS2 pro samples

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
