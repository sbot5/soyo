# soyo

A QQ group member who lives on a Mac. The core is written in Go, with one goroutine per chat. Features are small scripts under `tools/` that work as soon as you drop them in.

Being rewritten. You can now chat with her in the terminal, in QQ direct messages and in groups. She remembers things, looks up memes, watches bilibili and Douyin, reads web pages, and can say a line in her own voice. [VISION.md](VISION.md) describes what she should become and how the code is split. Rules for coding agents are in [CLAUDE.md](CLAUDE.md).

## Running it

You need a Mac with Go, ripgrep, ffmpeg and the [Antigravity CLI](https://antigravity.google) (`agy`, logged in). Data lives in `~/soyo`. Set `SOYO_HOME` to put it elsewhere.

| File | Contents |
| --- | --- |
| `config.json` | `owner` is the owner's QQ number, `names` are her names (the first one is used in the chat log), and `model` is the model name. To connect QQ, add `url` and `token` (a OneBot v11 forward WebSocket) and `groups`. To use tools, add `tools` (absolute paths of one or more tool folders) and `env` (environment variables passed to the tools) |
| `mind/soul.md` | Who she is and how she talks |
| `mind/owner.md`, `mind/group.md` | Appended to the persona to tell her whether this is the owner's direct messages or a group |
| `memory/` | What she remembers, one Markdown file per fact, with a summary on the first line. `owner/` is used only in the owner's direct messages, `public/` everywhere, and the rest is split by group number. You can open and edit the files directly |
| `journal/` | The chat log, one file per day |

```sh
go run ./cmd/soyo talk   # chat with her in the terminal as the owner, no QQ needed
go run ./cmd/soyo        # connect to QQ
```

Changes to files in `mind/` take effect from the next message, without a restart.

`tools/` in this repository has five tools. To add one, see [tools/README.md](tools/README.md). The `voice` tool needs a separate local copy of Qwen3-TTS, with its path in `SOYO_TTS` under `env`. The voice sample is not in this repository.

In the owner's direct messages she can run commands and change files on this Mac without asking again. Only set `owner` to someone you trust.

The character Soyo Nagasaki is from *BanG Dream! It's MyGO!!!!!* and belongs to its rights holders. This repository contains no character assets, persona drafts or voice samples.
