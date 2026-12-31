# soyo

A QQ group member who lives on a Mac. The core is written in Go, with one goroutine per chat. Features are small scripts under `tools/` that work as soon as you drop them in.

Being rewritten. You can now chat with her in the terminal, in QQ direct messages and in groups. Memory and tools are not connected yet. [VISION.md](VISION.md) describes what she should become and how the code is split. Rules for coding agents are in [CLAUDE.md](CLAUDE.md).

## Running it

You need a Mac with Go and the [Antigravity CLI](https://antigravity.google) (`agy`, logged in). Data lives in `~/soyo`. Set `SOYO_HOME` to put it elsewhere.

| File | Contents |
| --- | --- |
| `config.json` | `owner` is the owner's QQ number, `names` are her names (the first one is used in the chat log), and `model` is the model name. To connect QQ, add `url` and `token` (a OneBot v11 forward WebSocket) and `groups` |
| `mind/soul.md` | Who she is and how she talks |
| `mind/owner.md`, `mind/group.md` | Appended to the persona to tell her whether this is the owner's direct messages or a group |

```sh
go run ./cmd/soyo talk   # chat with her in the terminal as the owner, no QQ needed
go run ./cmd/soyo        # connect to QQ
```

Changes to files in `mind/` take effect from the next message, without a restart.

In the owner's direct messages she can run commands and change files on this Mac without asking again. Only set `owner` to someone you trust.

The character Soyo Nagasaki is from *BanG Dream! It's MyGO!!!!!* and belongs to its rights holders. This repository contains no character assets, persona drafts or voice samples.
