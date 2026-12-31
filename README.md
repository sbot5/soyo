# soyo

A QQ group member who lives on a Mac. The core is written in Go, with one goroutine per chat. Features are small scripts under `tools/` that work as soon as you drop them in.

Being rewritten. You can now chat with her in the terminal, in QQ direct messages and in groups:

- She remembers things, sends stickers and sees the images people post.
- She looks up memes, watches bilibili and Douyin, reads web pages, and can say a line in her own voice.
- When a busy group has just gone quiet, she sometimes chimes in on her own.
- In the owner's direct messages she is always reachable. Big jobs run in the background. If the owner speaks while she is in the middle of something, that work moves to the background too, and she answers first. That is also how she adds tools to herself.
- At four every morning she goes through the day's chats and writes down what will be useful later.

[VISION.md](VISION.md) describes what she should become and how the code is split. Rules for coding agents are in [CLAUDE.md](CLAUDE.md).

## Running it

You need a Mac with Go, ripgrep, ffmpeg and the [Antigravity CLI](https://antigravity.google) (`agy`, logged in). Data lives in `~/soyo`. Set `SOYO_HOME` to put it elsewhere.

| File | Contents |
| --- | --- |
| `config.json` | See below |
| `mind/soul.md` | Who she is and how she talks |
| `mind/owner.md`, `mind/group.md` | Appended to the persona to tell her whether this is the owner's direct messages or a group |
| `mind/work.md` | System prompt for background jobs |
| `mind/dream.md` | System prompt for tidying up the past day's chats at four in the morning |
| `stickers/` | One image per sticker. The file name without its extension is the sticker's name |
| `memory/` | What she remembers, one Markdown file per fact, with a summary on the first line. `owner/` is used only in the owner's direct messages, `public/` everywhere, and the rest is split by group number. You can open and edit the files directly |
| `journal/` | The chat log, one file per day |

| `config.json` | Contents |
| --- | --- |
| `owner` | The owner's QQ number |
| `names` | Her names. Any of them calls her. The first one is used in the chat log |
| `model` | The model she chats with |
| `heavy` | The model for the nightly tidy-up. Defaults to `model` |
| `worker` | The model for background jobs. Defaults to `heavy`. Names starting with `gpt-` go to Codex, with the effort in brackets, for example `gpt-6.3-astra[medium]` |
| `url`, `token`, `groups` | For connecting QQ: the address and token of a OneBot v11 forward WebSocket, and the groups she is in |
| `chime` | Minimum number of minutes between two unprompted messages in a group. Leave it out and she never chimes in |
| `tools` | Absolute paths of one or more tool folders |
| `env` | Environment variables passed to the tools |

```sh
go run ./cmd/soyo talk   # chat with her in the terminal as the owner, no QQ needed
go run ./cmd/soyo        # connect to QQ
```

Changes to files in `mind/` take effect from the next message, without a restart.

To hand background jobs to Codex, log in to the Codex CLI, then install its ACP adapter. It needs Node and brings its own copy of Codex, about 400 MB:

```sh
npm install --prefix ~/soyo/acp @agentclientprotocol/codex-acp@2.18.0
```

`tools/` in this repository has five tools. To add one, see [tools/README.md](tools/README.md). The `voice` tool needs a separate local copy of Qwen3-TTS, with its path in `SOYO_TTS` under `env`. The voice sample is not in this repository.

In the owner's direct messages she can run commands and change files on this Mac without asking again. Only set `owner` to someone you trust. Jobs given to Codex run in its own sandbox. When they need to leave it, Codex reviews the request itself and does not ask either.

The character Soyo Nagasaki is from *BanG Dream! It's MyGO!!!!!* and belongs to its rights holders. This repository contains no character assets, persona drafts or voice samples.
