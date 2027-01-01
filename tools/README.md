# How to add a tool

A tool is a folder. Put it in any directory listed under `tools` in `config.json` and she can use it from the next message. There is no Go code to change and nothing to restart.

```
dice/
  tool.json   its name, when to use it, its parameters and who may use it
  run         an executable that can run inside the sandbox
```

## tool.json

```json
{
  "name": "dice",
  "description": "Roll one die.",
  "input": {
    "type": "object",
    "properties": {"sides": {"type": "integer", "description": "Number of sides"}},
    "required": ["sides"]
  },
  "audience": "everyone"
}
```

She decides whether to use a tool from `description` alone, so say clearly what it finds and when to use it. The tools here describe themselves in Chinese, because that is what she reads. `input` is the JSON Schema of the parameters.

| `audience` | Who can use it |
| --- | --- |
| `everyone` | Anyone who calls her |
| `owner` | Turns where the owner calls her, in direct messages and in groups |
| `private` | Only the owner's direct messages. Use this for anything that changes things or touches private content |

## run

- Parameters arrive as JSON on standard input.
- Write the result as text to standard output. Anything past 4,000 characters is cut off.
- If it cannot be done, exit with a non-zero status and put the reason on the last line of standard error, where she will see it. All of standard error goes to the log.
- A run is stopped after 90 seconds, including its child processes. Drawing uses [`drawTimeoutSeconds`](../README.md#reply-and-drawing-settings), five minutes by default. A group turn that calls `draw` gets that allowance once on top of its usual three minutes.

| Environment variable | Purpose |
| --- | --- |
| `SOYO_IMAGE` | Temporary input path for the last image attached to the triggering message. Only an explicit draw edit can also use a quoted or recent reference. |
| `SOYO_OUT` | A temporary folder. Images, `.wav` and `.mp3` files put here are sent straight to the chat |
| `SOYO_SEE` | A temporary folder. Images put here are shown only to her. Each can be at most 10,000 bytes, but there can be several |
| `SOYO_DATA` | Absolute path to the tool's persistent directory under `$SOYO_HOME/tool-data/<name>`. Example runs share a temporary directory for one batch. |
| `SOYO_CHAT_TYPE` | `private` or `group`. Empty outside chat. |
| `SOYO_GROUP_ID` | Decimal group ID. Empty outside a group. |
| `SOYO_USER_ID` | Decimal QQ ID of the sender who triggered the turn. Empty for unsolicited replies, background reports and example runs. |
| `SOYO_MENTION_IDS` | Comma-separated QQ IDs directly mentioned by that sender, in order without duplicates. Excludes the bot, `@all`, quotes and forwards. Empty if none. |

## Permissions

The core assigns access by directory under a trusted tool root. The folder name must match `name`. A manifest cannot grant permissions. Use real directories and regular files for `tool.json`, `run` and the files returned through `SOYO_OUT` and `SOYO_SEE`. Links and special files are rejected. The core reads up to 8 MiB per manifest or output file. Larger files fail the call or prevent discovery.

Each invocation runs in a macOS sandbox. A new tool can read its own directory and use system commands, libraries and the Command Line Tools Python. Its working directory, home and temporary storage are private to the call. It has no network access and inherits neither the service environment nor arbitrary `config.json` variables. Use paths relative to the script for bundled data. Only ordinary tools, `draw` and `reverse` get the current attachment.

| Directory | Extra access |
| --- | --- |
| `cs` | Read-only samples in `$SOYO_CS/raw`. Local lineup images stay under `cs/assets`. |
| `voice` | Read the virtual environment, model and `data/chat.wav` and `data/chat.txt` under `SOYO_TTS`. Use the local Python runtime, Metal and IOSurface shared events, offline. |
| `github`, `meme`, `x` | Outbound web requests. |
| `haidou` | Web requests to fixed public data sources only. Never accept a user-supplied URL. Read and write its own `SOYO_DATA` directory, with no execute grant or access to the parent. No chat context. |
| `haidou_player` | Current chat identity and its own persistent directory. No network or attachments. |
| `wanmei` | Web requests and the configured `SOYO_WANMEI_TOKEN` and `SOYO_WANMEI_STEAMID`. |
| `bili`, `douyin` | Web requests, the parent directory listing, `frames.py`, Homebrew ffmpeg and its CA bundle. |
| `reverse`, `web`, `xiaoheihe` | Web requests, Homebrew uv and its managed Python. Each tool has a separate writable dependency cache under `~/Library/Caches/soyo/uv/<name>`. Only `web` and `xiaoheihe` can launch the installed Playwright browser and register or look up its Chromium process ports. |
| `draw` | Web requests. Edits can use ffmpeg and ffprobe for GIFs. GPT uses Node, the bundled Codex CLI, a temporary Codex home linked to the login, macOS user lookup and the system CA bundle. Nano Banana uses `agy`, its existing `~/.gemini/antigravity-cli` state, the SSH connection hint when present, system certificate verification and a local TCP listener. Only the AGY executable can open that listener. |

The network grant allows outbound TCP and DNS resolution. It blocks outbound connections to localhost but does not isolate the entire LAN. Check public addresses in tools that fetch user-supplied URLs.

Storage and chat context require separate grants. Only `haidou_player` receives the four chat variables. The core derives them from QQ events and refuses calls to context-enabled tools when multiple senders trigger one turn. Never take identity from prompts, arguments or configuration. A tool with both network and chat access must never send QQ identities, group IDs or mentions to external services.

The sandbox isolates tools. All chats using a tool share its directory. Keep group data separate by chat type and group ID. Scope personal data to the verified sender. Bind and unbind accounts only for `SOYO_USER_ID`. Refuse personal reads and writes when it is empty.

Set the named resource variables under `env` in `config.json`. Keep local paths and secrets out of the tool. Tools with network, storage or chat access and `voice` require a full review before trial calls. A new tool cannot claim one of those names or the read-only sample grant for `cs`. Changing any grant requires a core change.

Tools have no test files. Run it once by hand and look at what comes out.

## ARAM Mayhem

`haidou` uses [AramHex](https://github.com/czgreat/aramhex-data) under [CC BY-NC 4.0](https://creativecommons.org/licenses/by-nc/4.0/). Credit the source and use it only for noncommercial purposes. The tool reads the normal ruleset for mainland China, checks each file against the published SHA-256 and checks for a new snapshot hourly on demand. It receives neither player bindings nor QQ identity.

- Use `{}` for the top ten champions by win rate. Set `hero` to a Chinese name, title or supported nickname for the rank, options by rarity and three-item builds.
- For up to three choices, pass their names in `augments` alongside `hero`. The chat model reads the screenshot. The tool receives names only. It ranks choices by historical outcomes with that champion, excludes small samples and reports sample sizes. Compare playstyles and team needs. End-of-game holdings alone cannot show what caused a win.

### Player links and group bindings

`haidou_player` builds a direct [ARAMKit link](https://aramkit.cn/zh-CN/rating) for a mainland China game name and five-digit tag. It never fetches a record. Opening the link sends the game name and tag to ARAMKit. Keep the link intact and do not infer results from it. For screenshots, the chat model reads only the requested player's visible Mayhem results. It sends one win or loss per distinct game to `summary`, adding kills/deaths/assists only for complete rows. The win rate covers visible results only. Totals state how many rows had all three numbers. Neither links nor summaries write a binding.

- `{"action":"player","game_id":"Test Dummy#00001"}` works without a binding, including in private. It never changes a binding.
- `bind` with `game_id` sets or replaces the sender's one ID in this group. This is a self-declared ID. It becomes visible to group members who mention the sender. `unbind` removes only that binding.
- `self` uses the sender's binding. `mention` requires one directly mentioned member. Mention soyo as well to trigger the request. Do not supply a QQ number or a group ID.

For `bind` and `unbind`, pass the signed message number as `source`. The core checks the current sender's direct request, the requested operation, and the full game ID against the message text. Use the explicit phrasing in the tool description. Quotes, forwards and other speakers' unread lines cannot authorize changes. The tool gets no message body. Names can contain spaces and punctuation, subject to display safety checks.

Only a triggered group turn with one sender can use stored bindings. They live in `$SOYO_HOME/tool-data/haidou_player/bindings.db`, keyed by group and sender. The online statistics tool cannot read them.

## Lookups and images

| Tool | Scope and setup |
| --- | --- |
| `x` | Read public posts, conversations, profiles and trends via FxTwitter. No account or keyword search. |
| `xiaoheihe` | Read the public Xiaoheihe feed, search posts and PC games, or open a shared post or game page. Uses the headless Chromium installation below. No account. A verification prompt stops the lookup. |
| `github` | Search public repositories or read an overview, README, tree or source lines on the default branch. Uses the anonymous GitHub API. |
| `web` | Read a public page or use `render: true` for a static image of up to three pages. Rendering skips JavaScript and uses the same public-address checks for resources. Install the headless browser with `uv run --with playwright python -m playwright install --only-shell chromium`. |
| `reverse` | For explicit reverse searches, send the image attached to that message to Baidu via PicImageSearch. Results are possible sources. |
| `draw` | GPT by default via the local Codex CLI bundled with the ACP install. For an explicit Nano Banana request use `model: nanobanana`. This uses the signed-in [Antigravity image generator](https://antigravity.google/blog/nano-banana-3/). AGY chooses the image model. |
| [`cs`](cs/README.md) | Send local CS2 lineup images and look up pro positions, plants and throws. Set `SOYO_CS` to the directory containing `raw`. |
| [`wanmei`](wanmei/README.md) | Public Perfect World profiles and Valve matchmaking stats. Recent platform matches need a local login and a public match list. |

For edits, `draw` uses the attached image first, then a direct image in a reply to the requester or soyo in this chat. A failed or ineligible reply never selects another image. Without either, `reference` can select the requester's latest upload (`original`) or the latest drawing returned to that person (`result`). The more recent one is the default. Every chat tracks these references for three hours, beyond the 30-message text window. The journal stores message IDs and who requested the image. The bridge retrieves the original file on demand. Forwarded images and other people's uploads are excluded.

For Nano Banana, sign in to `agy` with a personal Google account. Each call uses a temporary home for its project and the bundled image-only profile (`draw/agent.md` or `draw/edit.md`). The AGY state directory stays shared. Drawing uses the existing subscription. AGY selects the image model.

Install `uv` on the Mac for Python script dependencies. For `reverse`, install Python 3.12 with `uv python install 3.12` so that `lxml` can use a prebuilt wheel inside the sandbox. Keep credentials out of chat, prompts and Git. External searches and drawing send the query, image or prompt to their respective providers.
