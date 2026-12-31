# For coding agents

Read [VISION.md](VISION.md) first. This repository is a rewrite. The previous version collapsed under defensive code and piles of tests, and these rules exist to keep that from happening again. `scripts/check.sh` enforces the ones a script can check, and CI runs it too.

## Choosing a change

Start with the result the owner wants and an example that would show it works. Follow that example through the existing code and check local changes before editing. Preserve other work. If an assumption affects the design, try the smallest experiment that can settle it.

Prefer improving an existing tool. If a new folder under [tools/](tools/README.md) is enough, keep the core unchanged. For a larger change, split it where each part has an observable result. Use this as a guide and skip steps that add no evidence.

## How much to write

- Keep the smallest complete implementation. If the task sets a line limit, flag a conflict before exceeding it.
- Cover only the cases in the task. Do not extract an interface for a single implementation, and do not add switches nobody asked for.
- Check external input once, where it enters: QQ messages, model replies, tool output and config files. After that, trust your own code.
- Return errors and log one line at the outermost level. No retries, fallbacks or compatibility branches unless the task asks for them by name.
- Comments explain only the reasons that the code cannot show.

## Tests

- Check the original example at the entry point the user relies on. For a tool, run it with sample input and inspect the text and any output files. Keep test fixtures out of tool folders.
- Test only behaviour that someone in a chat can see, plus the two hard lines in VISION.
- At most one test file per package. Across the repository, test lines stay within a third of production lines.
- Do not write a test for every error branch, test private functions or mock your own code. There are only two fakes: a fake QQ bridge and a fake model process.
- To fix a bug, reproduce it first, then fix it, and add at most one test case.

## Language

- Docs and commit messages are in English. A commit message is `<type>: <what changed>`.
- Everything she reads or says stays in Chinese: prompts, tool descriptions and tool output.

## Never commit

Real accounts, group numbers, chat logs, persona drafts, voice samples or credentials. This repository is public, and what has been pushed cannot be taken back. Make up every example.

## Handing over

Review the entire change, including new files. Remove unrelated edits and unnecessary branches. Check the result against the original request and repeat the affected checks after a correction.

Run `scripts/check.sh` before delivery. For a core candidate, the controller runs the checks in isolation after the editor hands over the files. Report the result, evidence, what you removed and anything left undone or unverified. Include `git diff --stat` when you have Git access.
