# Tools

Give a tool its own directory in a configured root. The host discovers it on the next message. The [protocol](../docs/tool-protocol.md) covers the process boundary. Use Chinese for installed descriptions and output. Keep fixtures and private data outside tool folders.

## Minimal tool

Save this as `tools/double/tool.json`. The escaped description reads "double an integer" in Chinese.

```json
{
  "name": "double",
  "description": "\u5c06\u6574\u6570\u7ffb\u500d",
  "audience": "everyone",
  "input": {"type": "object", "properties": {"n": {"type": "integer"}}, "required": ["n"]}
}
```

Save this as `tools/double/run` and make it executable with `chmod +x tools/double/run`. For `{"n":21}` it prints `42`.

```python
#!/usr/bin/env python3
import json, sys

n = json.load(sys.stdin).get("n")
if type(n) is not int:
    sys.exit("\u8bf7\u8f93\u5165\u6574\u6570")
print(n * 2)
```

Use a unique folder name matching `[a-z][a-z0-9_]{0,47}`. Built-in names are reserved. Choose `everyone`, `owner` for owner-triggered turns, or `private` for the owner's private chat only.

## Run

Read one JSON object from stdin. Write text to stdout. On error, exit nonzero with a safe explanation on the final stderr line. The host keeps the first 64 KiB of stdout and the last 64 KiB of stderr. Returned text is limited to 4,000 characters. Resolve bundled files relative to the executable. The working directory is temporary.

- `SOYO_OUT` delivers media in name order. Use `.wav` or `.mp3` for voice and images otherwise. For one [text card](../docs/tool-protocol.md#sending-a-text-card), write only `forward.json` with a JSON array of 1 to 50 nonblank strings, up to 1,000 characters each. Each string becomes a separate message in that card. `SOYO_SEE` is for model-only images up to 10,000 bytes each.
- Use regular files without links. Each directory accepts 16 files. Each file is limited to 8 MiB and delivery to 32 MiB per call. The host handles delivery and receipts.
- Calls normally have 90 seconds. Set `timeout` in the manifest to request up to 3600 seconds. The [operator cap](../README.md#reply-and-tool-settings) and group lookup budget still apply. After 15 seconds for a network lookup or two seconds for other tools, the host tracks the same call in the background. The original chat receives the interpreted result or attachments. Keep output suitable for that audience.

## Permissions

The macOS sandbox gives each call its own temporary home. An offline tool needs no grant. To request a network connection and cache, add `"requires": ["network", "storage"]` to its manifest. The owner grants both under the tool name in [grants.json](../README.md#tool-grants). Missing required grants hide the tool. Access is checked again before each launch.

| Permission | Access |
| --- | --- |
| `network` | Outbound TCP and DNS. Localhost is blocked. Validate public destinations. Group searches share four calls in 90 seconds, even with a longer `timeout`. |
| `network-job` | Same connectivity for an explicitly approved non-search task such as image generation. Requires its own grant. |
| `storage` | `SOYO_DATA` persists across calls. All chats share the tool's directory. Separate records by group and sender. |
| `identity` | `SOYO_CHAT_TYPE`, `SOYO_GROUP_ID`, `SOYO_USER_ID` and `SOYO_MENTION_IDS`. May only be combined with `storage`. |
| `image` | `SOYO_IMAGE` points to the calling message's last direct image, if available. |
| `reference` | With `image`, allows one eligible quoted or historical image. See below. |
| `media` | Shared `frames.py` and ffmpeg. |
| `ffmpeg` | ffmpeg and ffprobe without the shared helper. |
| `uv` | Homebrew uv, managed Python and a per-tool cache. |
| `browser` | Playwright Chromium. |
| `read:SOYO_KEY/path` | Read just this path beneath the directory configured in `env.SOYO_KEY`. |
| `local-model:SOYO_KEY` | Execute the local `.venv`, managed Python and Metal runtime. Combine only with `read` paths under the same key. |
| `env:SOYO_KEY` | Pass this configured value only on installed calls. Reserved protocol variables cannot be set this way. |
| `codex-login`, `agy-login` | The selected CLI and its login on installed calls. Mutually exclusive at launch. |

### Per-call resources

Most tools need only `requires`. A tool with `select` also implements `run --resources`. The host runs it with the same input in a separate offline sandbox without grants. Print a JSON array of the options needed for this call. The normal `run` receives only the required and selected grants. An undeclared, ungranted or conflicting selection stops the call.

Choose from `image`, `reference`, `ffmpeg`, `env:SOYO_KEY` and the two login grants. For example, [draw](draw/run) requests a single login and adds image access and media utilities for edits. [wanmei](wanmei/run) requests account values only for platform queries. Keep provider and action logic inside the tool.

### Image references

A tool with `image` and `reference` gets one image. The requester's direct attachment wins, followed by a direct image quoted from that person or the bot in the same chat. An ineligible quote prevents history lookup. Forwarded images are for reading only.

With no attachment or quote, pass `"reference":"original"` for the requester's last direct image or `"reference":"result"` for a result returned to them by a reference tool in this chat. The window is three hours. Only an explicit per-call request for `reference` can default to the newer one when the argument is omitted.

### Direct commands

Use the verified sender and direct mentions. Ignore IDs supplied as claims in text. For tools with both `identity` and `storage`, declare `confirm` in the manifest. See [player bindings](haidou_player/tool.json) for exact phrases and prefixes with a single named value.

For a protected action pass only `action`, the signed integer message number `source` and the required value. The host matches the current speaker's direct request. Quotes, forwards, withdrawn messages and terminal input cannot authorize a change. Validate game IDs in the tool.

## Checking a tool

Use an original example and a nearby case. For the tool above, use `[{"input":{"n":21},"want":["42"]},{"input":{"n":-2},"want":["-4"]}]`. Trusted [examples](../examples/) live outside the editor's scope.

`want` lists required text fragments. `files` checks ordered `image` or `record` attachments. For a text card, set `"files":["forward"]` and use `want` to check the text in the card. Registered cases may name original JPEGs under `assets/`. Use `image: true` for a synthetic JPEG and `frames: true` to check decodable JPEG frames. Examples use the regular sandbox with a temporary cache shared across the batch. They receive no chat identity, login or secret environment values. Review privileged changes before execution and review the tested diff before installation.

## Bundled tools

- [CS2](cs/README.md) and [Perfect World](wanmei/README.md) describe the local inputs. Set resource paths and secrets under `env` in the private configuration.
- `haidou` uses [AramHex](https://github.com/czgreat/aramhex-data) under [CC BY-NC 4.0](https://creativecommons.org/licenses/by-nc/4.0/). Credit the source and use it only for noncommercial purposes. It checks snapshot hashes and refreshes on demand after an hour.
- `haidou_player` stores a sender's binding per group. It builds [ARAMKit](https://aramkit.cn/zh-CN/rating) links and summarizes visible results. Opening a link discloses the game ID to ARAMKit. The tool does not fetch match history.
- `bili` and `douyin` use ffmpeg for frames. `meme`, `github` and `x` read public sources. `web` rendering and `xiaoheihe` use Chromium. Install it with `uv run --with playwright python -m playwright install --only-shell chromium`.
- `reverse` sends the requested attachment to Baidu. Install Python 3.12 with `uv python install 3.12` for PicImageSearch. External tools can send queries, prompts or images to their providers.
- `voice` uses a local Qwen3-TTS installation. Keep samples outside Git. `draw` uses the Codex CLI by default or AGY for Nano Banana. Sign in to the selected provider. AGY uses separate [generation](draw/agent.md) and [editing](draw/edit.md) profiles.
