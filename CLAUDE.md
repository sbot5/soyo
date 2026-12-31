# For coding agents

Read [VISION.md](VISION.md) first. This repository is a rewrite. The previous version collapsed under defensive code and piles of tests, and these rules exist to keep that from happening again. `scripts/check.sh` enforces the ones a script can check, and CI runs it too.

## How much to write

- Every task comes with a line limit. If you are about to exceed it, stop and say why instead of adding layers.
- Cover only the cases in the task. Do not extract an interface for a single implementation, and do not add switches nobody asked for.
- Check external input once, where it enters: QQ messages, model replies, tool output and config files. After that, trust your own code.
- Return errors and log one line at the outermost level. No retries, fallbacks or compatibility branches unless the task asks for them by name.
- Comments explain only the reasons that the code cannot show.

## Tests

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

`scripts/check.sh` passes. Report `git diff --stat`, what you removed, what you left undone and what you did not verify.
