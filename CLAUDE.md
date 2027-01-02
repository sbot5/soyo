# soyo

[Module responsibilities](VISION.md) | [Tool protocol](docs/tool-protocol.md)

Tools using existing permissions can be added while soyo is running.
Keep tool-specific logic in `tools/<name>/`. Chat and acceptance examples
use the same sandboxed runner.

`mind` decides when to act and where to send results. `capabilities` runs
jobs, tests and publishes tools, and builds and switches core versions.
It may use the model APIs in `infra`. Only `mind` combines actions with QQ
and memory. `memory` owns record changes, forgetting and follow-up state.
`memory` and `infra` have no internal imports.

Keep protocol negotiation, foreground and background state, permissions
and rewind cursors in `infra`. Each Chat serializes context and delivery.
Jobs own independent task sessions and slow tool processes. Save the
result before reporting it. Reuse an existing installation receipt after
interruption. Emergency rollback must be able to switch the local binary
while tool publication waits.

On macOS run `scripts/check.sh` from the working tree. It includes untracked
sources, checks the package boundaries and runs the race detector. Use
isolated homes, simulated bridges and adapters, and local Git remotes for
acceptance. See the [operator guide](README.md) for migration and rollback.
