# soyo

soyo is a QQ group member who runs on macOS. She keeps separate conversations and memories, uses local tools and can work on jobs for her owner. You can also talk to her in a terminal.

[Module responsibilities](VISION.md) | [Current implementation](CLAUDE.md) | [Tool guide](tools/README.md) | [Tool protocol](docs/tool-protocol.md)

## Running it

Install Go 1.27, ripgrep, ffmpeg and a model provider. Gemini uses the signed-in [Antigravity CLI](https://antigravity.google). For Claude or Codex, install Node and the corresponding ACP adapters. Run the following from the source tree for a fresh installation.

```sh
export SOYO_HOME="${SOYO_HOME:-$HOME/soyo}"
mkdir -p "$SOYO_HOME/bin" "$SOYO_HOME/mind"
npm install --prefix "$SOYO_HOME/acp" @agentclientprotocol/claude-agent-acp@0.120.1 @agentclientprotocol/codex-acp@2.18.0
go build -o "$SOYO_HOME/bin/soyo" ./cmd/soyo
cp scripts/run.sh "$SOYO_HOME/bin/"
```

Keep `SOYO_HOME` private and outside Git. Create `mind/soul.md` for the persona, `mind/owner.md` and `mind/group.md` for each audience, `mind/work.md` for jobs and `mind/dream.md` for nightly reflection. Add sticker images to `stickers/`.

Create `config.json` with mode `0600`. This example uses a fictitious owner for a terminal session. Replace the owner before first use. The owner's private session and delegated jobs can run commands and edit files on this Mac.

```json
{
  "owner": 1,
  "names": ["Soyo"],
  "model": "gemini",
  "models": {"gemini": "gemini-4-neon-medium", "codex": "gpt-6.3-astra[medium]"}
}
```

Run `"$SOYO_HOME/bin/run.sh" talk` for the terminal. To connect QQ, add the OneBot v11 forward WebSocket `url`, `token` and allowed `groups`, then run `"$SOYO_HOME/bin/run.sh"`. Use a separate home for tests. First use binds the directory to `owner.id`. Back it up with the data. A different owner needs another home.

## Configuration

| Setting | Use |
| --- | --- |
| `names`, `bots` | Names that call her and bot accounts to ignore. The first name appears in the journal. |
| `models`, `model` | Alias map and default alias. Model IDs starting with `claude-` or `gpt-` use Claude or Codex. Other IDs use AGY. |
| `heavy`, `worker` | Nightly model and tool or core development model. They default to the chat model and then `heavy`. Development needs a Codex worker and uses high effort. |
| `planner`, `life` | Core planning uses `gemini-4-neon-xhigh`. Omit `life` to disable independent activity. |
| `tools`, `env` | Absolute tool roots and named local resources. Per-tool grants live in a separate `grants.json`. |
| `groupOverrides` | Reply settings and requested tool time limits by group ID. Missing values inherit the global settings. |

### When changes take effect

Replace `config.json` or `grants.json` by atomic rename. The next turn reads the persona, tool roots, manifests, grants, local resources and reply settings. Each tool launch checks the files and grants again, including calls from a background task. Revoking access stops the next launch. An already running process keeps its original limits.

Restart for changes to the QQ bridge, groups, ignored accounts, names, model configuration or independent life. The owner can still switch models in chat. A different owner needs a separate home.

Invalid edits leave the last working chat settings in place and notify the owner on the next read. If the owner or resource policy cannot be verified as unchanged, resource grants are suspended. Offline tools remain available. Use `/reload` in private to recheck both files. Startup requires valid files.

### Tool grants

Store the grants in `$SOYO_HOME/grants.json` with mode `0600`. This example allows a reader to connect to the network and keep data.

```json
{"grants": {"reader": ["network", "storage"]}}
```

Review the [bundled example](docs/grants.example.json) and copy only the entries you intend to authorize. A missing file or `{"grants":{}}` grants nothing. The file must contain only the `grants` object. Keep credentials, paths, `env` and `tools` in `config.json`. Keep roots and tools owned by the service user and protected from other writers. See [permissions](tools/README.md#permissions) for local resources. Install matching tool folders with this build. Existing per-tool data stays in `tool-data/`.

The owner can manage a single tool with a direct, single-line QQ private message. Use `/grants reader` to inspect its current permissions, `/grant reader network storage` to add permissions or `/revoke reader network` to remove one. The host checks the complete result and replaces only `grants.json`. The reply shows the resulting list. The two Chinese phrases below also work when sent as standalone messages.

| Action | Message |
| --- | --- |
| Allow network | &#20801;&#35768; reader &#32852;&#32593; |
| Revoke network | &#25764;&#38144; reader &#32852;&#32593; |

The host handles these commands directly, including during a model turn. Group messages, quotes, forwarded content and model replies cannot issue a grant through this interface. A permission can be set before a new tool is installed. Granting access does not start a job, skip review or publish the tool. The owner's private shell and general work sessions retain their existing file access.

### Migrating an existing installation

Back up the private configuration before the switch. With the service idle, move the entire `grants` object from `config.json` into `grants.json` using the format above. Check that each entry is preserved. Remove the old key from `config.json` before starting the new build. The new loader rejects inline grants even when a separate file exists. Keep a previous build that reads both files. If you need to return to an older single-file build, merge the **current** grants into the main file while stopped so revoked permissions stay revoked.

Update the tool folders and private configuration together before restarting. The previous grant labels and timeout key are rejected. Keep existing `env` paths and values. The following table maps the previous settings to the new ones.

| Previous setting | Replacement |
| --- | --- |
| `drawTimeoutSeconds` | Rename to `toolTimeoutSeconds` globally and in each `groupOverrides` entry. Keep its numeric value. |
| `draw` with `network`, `image` and `drawing` | Grant `network-job` and the login you want to use, `codex-login` for GPT or `agy-login` for Nano Banana. Editing also needs `image`, `reference` and `ffmpeg`. Grant both logins only to enable both providers. A call gets at most one. |
| `cs-samples` | `read:SOYO_CS/raw` |
| `speech` | `local-model:SOYO_TTS`, `read:SOYO_TTS/model`, `read:SOYO_TTS/data/chat.wav` and `read:SOYO_TTS/data/chat.txt` |
| `wanmei-account` | Keep `network`. Grant `env:SOYO_WANMEI_TOKEN` and `env:SOYO_WANMEI_STEAMID` for platform lookups. Official lookups use only `network`. |

### Reply and tool settings

Send `/config` directly in private to see current values. `/config chime 180` changes the global interval. `/config 2 chime 0` disables it in the second configured group. `/config 2 chime default` restores inheritance. The command uses group positions starting at one. Successful edits take effect immediately.

`chime` is in minutes and defaults to off. `chimeMessages` defaults to 15 and `quietSeconds` to 45. `followupSeconds` defaults to 60. Set it to zero to require a fresh call. `toolTimeoutSeconds` caps explicit manifest timeouts. It accepts 1 to 3600 seconds and defaults to 300. The bundled `draw` tool requests 3600, so `/config 2 toolTimeoutSeconds 240` limits it to four minutes in the second group. Calls without a requested timeout keep the usual 90 seconds.

### Models and groups

Each agent connection requests [ACP v2](https://agentclientprotocol.com/protocol/v2/migration) and uses the version returned by the adapter. A chat normally keeps its own session and adds unread messages. After a restart it tries to resume. A missing session, changed instructions, permissions or model, a long context or three hours of silence can cause a fresh session with a memory index and recent visible messages.

The owner can use `/model` to inspect the current choice or `/codex` and other configured aliases to switch. Append `all` to switch all chats. For an optional second Gemini login, create a private `agy-backup/` under the data directory and run `HOME="$SOYO_HOME/agy-backup" agy login --no-browser` as the service user. When the primary runs out, the backup needs at least half its weekly quota and available short-term quota. Otherwise chats use `models.codex`.

Approve or reject invitations and applications privately with `/approve CODE` or `/reject CODE`. Add a group to `groups` separately. A busy group can handle one extra mention. Group research allows four lookups in 90 seconds. After the fourth lookup the model has 25 seconds to finish before the host asks it to wrap up. Downloads of individual QQ images are limited to 8 MiB.

In private and group chats, soyo waits for a complete reply before sending its text. More than 300 characters across all parts become one forwarded message. Replies of 300 characters or fewer keep their original splits. Stickers and progress notices for background work are separate.

## Memory and independent activity

Back up `journal/`, `memory/`, `jobs/`, `tool-data/`, `life/`, `sessions.json` and `routine.json` along with the private setup. Memory consists of editable Markdown notes. Forgetting clears attributable notes and reminders and filters the source messages from later recall. The journal retains the originals. Follow-ups require an agreement in the original group. Leaving ends that member's pending invitations. If soyo leaves, all invitations in the group expire.

QQ withdrawal erases the original journal text in that chat, removes linked note sources and reminders, and stops affected replies and tool calls. A verified [rewind cursor](https://agentclientprotocol.com/rfds/session-rewind) can restore the context before the latest batch. Otherwise the next turn rebuilds affected context. Existing notes without source information, job records, diagnostic logs and previously delivered messages may still contain information. Withdrawal does not undo completed actions. Use the job number to stop an independent assignment.

Set `life` to a Codex Max model such as `gpt-6.3-astra[max]` on a trusted Mac. Terminal mode does not start this schedule. A fresh setup wakes every two hours from noon through 22:00. Existing daily schedules stay in effect. The `routine` tool accepts a new daily schedule or a one-time `after_minutes` delay of 15 minutes to 30 days. Rest persists across restarts and leaves chat available. Missed wakes are skipped.

- Chat and nightly review can use `remember` with `kind=interest` to nominate a short public topic, including a topic from an unaddressed message. Its source stays in that chat. Life sees at most five distinct recent titles. Withdrawing or forgetting a source removes its suggestion from later wakes.
- Life keeps its experiences in `memory/self/topics/`, outside the chat search paths used by earlier builds. Only an explicitly public title and current summary are available to chat. Dated notes stay private. Making an entry private again stops subsequent sharing through memory. Past conversations and independent work remain. Life's `recall` searches only its own notes.
- `mind/soul.md` holds the core persona. `life/self.md` supplies changing public interests and habits as conversation context. `life/plans.md` is a short handover. Projects, journals and reading notes can stay under `life/`.

Life can run commands, access the network and publish its own work with `gh`. Life can read the service user's `~/.config/gh` login. The chat approval flow governs built-in jobs. The shell retains the remote permissions of this account. To enforce the same boundary on GitHub, use a dedicated login without write access to the soyo repository. Keep private services on loopback authenticated. Life writes in `life/`, including `life/.tmp/`, and does not inherit the host's SSH agent or token environment.

For software changes, life asks the owner privately through `share`. The owner can authorize `work` or `upgrade` in chat. Group reports through `fault` only run registered examples and ask the owner about a reproduced failure. They do not start repairs. Core deployment still requires separate confirmation.

## Jobs and reports

The owner can delegate privately or by mentioning soyo in a group. Each implementation job starts in its own `gpt-6.3-astra[max]` root session with the task and its relevant attachment. It has the owner's command and file permissions. Keep private material out of group requests. The job has no chat tool menu. Chat stays in its original session.

Use a job number to add instructions or an image, ask for progress or stop work. Private chat can manage all jobs. A group can address only its own jobs. An active v2 session accepts follow-ups during execution. If the session is opening or a previous insertion is pending, a new follow-up can be refused immediately so that progress and stop remain available. A connection without live insertion queues accepted follow-ups until the current turn finishes. Unconfirmed submissions are never replayed automatically. The program saves the result before sending one private report to the owner and a short status to the originating group. Group notifications omit job numbers. A missing receipt never triggers a resend.

Network lookups stay in the chat for up to 15 seconds. Other regular tools get two seconds. A call that takes longer continues in the same process under its original limits. The chat acknowledges the handoff once and leaves the answer to the background job. Regular tool replies omit job numbers. Attachments go to the original chat. When a slow tool returns text alone or model-only images, the chat model interprets them in a temporary session without tools. Voice delivery does not repeat the spoken text. Stopping the job cancels that process group. These calls take no follow-up instructions. A new call starts a new execution.

### How she develops a tool

Tool development needs a clean `main` checkout in `$SOYO_HOME/repo`, its `tools/` directory in `tools`, a repository-local Git author and a writable `origin`. An approved tool can be pushed and installed automatically. Use a disposable local remote for tests.

Give `work` a `task`, a `tool` name and [examples](tools/README.md#checking-a-tool). Use `plan` for advice or `hold` to defer publication. To release a checked tree or resume installation, send only `id` and `hold=false`. The controller checks the diff, runs isolated examples and obtains independent review. Tool work can resume after restart. Interrupted general jobs and core edits remain in history.

### Core upgrades

Use the matching [launcher](scripts/run.sh), Python 3, cached Go dependencies and the installation checkout. Neon plans and Codex builds. The owner receives the tested revision privately. Send `/deploy REVISION` or `/discard REVISION` as a direct private message. The launcher switches `bin/current` when idle and restores the previous build if startup takes over 90 seconds or the process exits in the first 10 minutes.

A stable release merges into `main` and pushes unless held. Finish a pending switch before replacing the launcher.

`/back` restores the previous local executable first. It cancels any ongoing publication and gives Git cleanup a short deadline. A busy checkout, a changed remote or a missing receipt can leave the repository and the running program at different revisions. If cleanup is unconfirmed, inspect the local log, the saved job and the local and remote revisions before retrying. Interrupted installations check their original commit against the remote before continuing.

The launcher shares `config.json`, `grants.json`, tools and data across builds. Test the previous executable against copies of the intended settings and tools before switching. Older builds can reject `toolTimeoutSeconds` inside `groupOverrides` and may lack the current permission checks. Keep a compatible previous build and matching backups.

## Credits

The character Soyo Nagasaki is from *BanG Dream! It's MyGO!!!!!* and belongs to its rights holders. This repository contains no character assets, persona drafts or voice samples.
