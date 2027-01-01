# soyo

A QQ group member who lives on a Mac. The core is written in Go, with an independent conversation for each chat. Features are small scripts under `tools/` that work as soon as you drop them in.

Being rewritten. You can now chat with her in the terminal, in QQ direct messages and in groups:

- She remembers things, sends stickers and sees the images people post. She can also open merged forwards and listen to voice messages.
- In a group she knows who the admins are and what titles people wear. She can mention someone, or just leave an emoji on a message. Long answers are folded into one card.
- When someone recalls a message, she forgets it, and it is erased from the chat log.
- She looks up memes, watches bilibili and Douyin, reads web pages, and can say a line in her own voice.
- When a busy group has just gone quiet, she sometimes chimes in on her own.
- She can talk through Gemini, Claude or Codex, and the owner switches between them with one message.
- She does real work for her owner, asked for in direct messages or in a group. Big jobs run in the background and she reports back when they finish. In direct messages she is always reachable: if the owner speaks while she is in the middle of something, that work moves to the background too, and she answers first.
- She can spend time on interests and projects of her own, and choose when to share them.
- She can add tools and test a new core. The owner decides whether to run it.
- At four every morning she goes through the day's chats and writes down what will be useful later.

[VISION.md](VISION.md) describes what she should become and how the code is split. Rules for coding agents are in [CLAUDE.md](CLAUDE.md).

## Running it

You need a Mac with Go, ripgrep, ffmpeg and at least one of these, logged in: the [Antigravity CLI](https://antigravity.google) (`agy`) for Gemini, Claude Code, or the Codex CLI. Claude and Codex are reached through their ACP adapters, which need Node and bring their own copies of both programs, about 800 MB:

```sh
npm install --prefix ~/soyo/acp @agentclientprotocol/claude-agent-acp@0.120.1 @agentclientprotocol/codex-acp@2.18.0
```

Data lives in `~/soyo`. Set `SOYO_HOME` to put it elsewhere.

| File | Contents |
| --- | --- |
| `config.json` | See below |
| `mind/soul.md` | Who she is and how she talks |
| `mind/owner.md`, `mind/group.md` | Appended to the persona to tell her whether this is the owner's direct messages or a group |
| `mind/work.md` | System prompt for general background jobs |
| `mind/dream.md` | System prompt for tidying up the past day's chats at four in the morning |
| `life/` | Her own notes, projects and blog. Only `self.md` joins the shared persona |
| `stickers/` | One image per sticker. The file name without its extension is the sticker's name |
| `memory/` | What she remembers, one Markdown file per fact, with a summary on the first line. `owner/` is used only in the owner's direct messages, `public/` everywhere, and the rest is split by group number. You can open and edit the files directly |
| `journal/` | The chat log, one file per day |

| `config.json` | Contents |
| --- | --- |
| `owner` | The owner's QQ number |
| `names` | Her names. Any of them calls her. The first one is used in the chat log |
| `models` | The models she can chat with, each under a short name, for example `{"claude": "claude-opus-5-6[low]", "codex": "gpt-6.3-astra[low]", "gemini": "gemini-4-neon-medium"}`. Names starting with `claude-` go to Claude and `gpt-` to Codex, with the effort in brackets. Everything else goes to `agy` |
| `model` | The short name she uses unless a chat has been switched |
| `heavy` | The model for the nightly tidy-up. Defaults to the one in `model` |
| `life` | Set to `gpt-6.3-astra[max]` to give her independent time and the permissions described below. Off when omitted |
| `worker` | General background jobs use this model and effort. Defaults to `heavy`. Tool and core development use the configured Codex model at high effort |
| `planner` | The read-only planner for core changes, `gemini-4-neon-xhigh` |
| `url`, `token`, `groups` | For connecting QQ: the address and token of a OneBot v11 forward WebSocket, and the groups she is in |
| `bots` | QQ numbers of known bots to ignore in groups. The owner is exempt. |
| `chime` | Minimum number of minutes between two unprompted messages in a group. Leave it out and she never chimes in |
| `tools` | Absolute paths of one or more tool folders |
| `env` | Environment variables passed to the tools |

```sh
mkdir -p ~/soyo/bin && go build -o ~/soyo/bin/soyo ./cmd/soyo && cp scripts/run.sh ~/soyo/bin/
~/soyo/bin/run.sh talk   # chat with her in the terminal as the owner, no QQ needed
~/soyo/bin/run.sh        # connect to QQ
```

Changes to files in `mind/` take effect from the next message, without a restart.

The owner can send these in any chat. The program answers them itself, so they work even when a model has run out of quota:

| Message | What it does |
| --- | --- |
| `/model` | Shows which model this chat uses and which ones it can switch to |
| `/claude`, `/codex`, or any other name from `models` | Switches this chat. She keeps her memory and the last 30 messages. Add `all` to switch every chat |
| `/back` | Goes back to the build that ran before her last upgrade |

When a model runs out of quota or its process dies, only that reply or job is lost. The owner is told why in direct messages, and the next message starts the process again. What the vendor itself says about quota or errors is never posted in a group.

## Busy groups and membership

While a group answer or tool is running, another person can mention her with a QQ @. One extra session can answer that person and quote the request. It uses public group tools and cannot write notes, start jobs or replace the main session. Ordinary messages stay in order. A mute notice stops the active replies in that group. Messages while muted are skipped.

The owner can mention her in a group to start a background job. The owner's messages stay on the main session and are handled separately from other members' requests. Members can use public tools and suggest new ones. She can suggest contacting the owner for approval.

For a group job, the owner receives the result as a single private forwarded message. The group gets a short status. Long reports are split into nodes inside the same card. A failed delivery is logged separately from the conversation. Details, failure reasons and candidate instructions stay out of the group session. Jobs started in private keep their normal replies.

Job numbers are unique across the running service. The owner can follow up on a group job, approve its plan or stop it in private with the same number. The report keeps its original delivery route. A group can only see or manage its own jobs. Restarting the service ends the jobs and clears their numbers.

A person can follow up without another mention for a minute. To break loops, after three rapid mentions, quotes or automatic follow-ups across separate replies, she pauses those triggers for that person for the rest of the minute. A rapid follow-up arrives within 12 seconds of her reply. The owner, other people and direct calls by name stay available.

The owner receives invitations and applications for configured groups in private. Use the exact `/approve CODE` or `/reject CODE` from that message. Each code is used once and expires on restart. Approving an invitation does not enable chat in that group. Add its number to `groups` separately.

## Time of her own

The QQ service runs one independent activity at a time across all chats. It starts at noon and wakes every 30 minutes through 23:30, in local time. Each wake opens a fresh Codex Max session. Busy and missed slots are skipped. She can change the daily window and interval with `routine`. That change survives restarts in `routine.json`. The terminal and upgrade smoke test never start this schedule.

She gets her core persona and her own `life/plans.md`. Her diary, reading, interests, projects and blog live in separate folders under `life/`. She can edit `life/self.md` to share changes in taste or habits with all chats. Private conversations and their notes stay separate. Only an explicit `share` enters the QQ queue, addressed to the owner or a configured group. Muting a group also stops these messages.

**Enable this only for a trusted installation.** This role can run commands and use the network. It can write under `life/` and in temporary directories. Keep projects and their local dependencies there. Shell startup files and host Git settings do not get write access. The signed-in GitHub CLI can still publish with the permissions of its account.

## How she develops a tool

When the owner asks for a new tool or a change to one, she passes the tool name in `work.tool` and the request, example and acceptance criteria in `work.task`. Codex (high) works from the repository root using [the project guide](CLAUDE.md) and [the tool contract](tools/README.md). She checks the result against the request and can send corrections back to the same job by ID. Using an existing tool does not start a development job.

## How she changes her own core

1. The owner can ask for a plan, or she can propose a change during her own time. A pending candidate or an active job blocks new core plans. Gemini Neon (xhigh) reads the installed source and plans the change. Failures of self-initiated jobs stay in the local log.
2. Codex (high) edits files in a fresh worktree. Interrupted work stays in its own `upgrade-*` directory. The controller commits locally and checks a clean copy in a macOS sandbox with a temporary home, synthetic configuration and a local ACP test double. It uses cached Go modules and permits loopback for tests. The nested suite uses short mode to avoid nesting `sandbox-exec`. Run the full `scripts/check.sh` separately to exercise the upgrade path.
3. The owner receives a private preview with a change summary and a 12-character revision. The candidate survives a restart without going live. Only a direct text from the owner in private can select `/deploy REVISION` or `/discard REVISION`. The installed revision and candidate file are checked before activation.
4. The program and its release record live in a single version directory. Approval renames the candidate link to `next`. After idle time, `run.sh` switches `current` to the approved directory in one rename. If it is not ready within 90 seconds or dies within 10 minutes, the previous build returns.
5. After 10 minutes the change is merged into `main` and pushed, unless the owner asked to hold the push.

This needs a clone at `~/soyo/repo`, a repository-local Git author, Python 3, cached Go dependencies and the matching `scripts/run.sh` installed at `~/soyo/bin/run.sh`. Install the launcher with this core. Older launchers expect a single binary at `next`. Before switching launchers, finish any pending upgrade and set aside old release files in `bin/` (including `last`, `next`, `release.json`, `candidate`, `candidate.json` and `broken`). The running program is `bin/current/soyo`, starting with `current` pointing at the initial `bin/` directory.

For public lookups, image tools and CS2 setup, see [tools/README.md](tools/README.md). Anyone in an enabled group can request a reading. The `voice` tool needs a separate local copy of Qwen3-TTS, with its path in `SOYO_TTS` under `env`. The voice sample is not in this repository.

The owner can have her run commands and change files on this Mac without being asked again. Only set `owner` to someone you trust. Jobs given to Codex run in its own sandbox. When they need to leave it, Codex reviews the request itself and does not ask either.

The sessions that read groups have no shell and no file access with any of the three models. When the owner asks for work in a group, she writes a task for a background job that never sees the chat. Other people cannot start one, but what they say can still colour how she words the task, so ask for anything delicate in direct messages.

The character Soyo Nagasaki is from *BanG Dream! It's MyGO!!!!!* and belongs to its rights holders. This repository contains no character assets, persona drafts or voice samples.
