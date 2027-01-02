# Tool protocol

A tool lives in `tools/<name>/`. Adding a tool that uses existing capabilities requires no Go changes or restart. The next turn discovers its manifest.

## One call

1. `tool.json` declares `name`, `description`, `audience` and an object schema in `input`. Use `requires` for resources, `confirm` for direct commands and `timeout` for a time request in seconds (default 90). The host enforces its own limits and lookup budget.
2. Read one JSON object on stdin. If the manifest lists `select` options, `run --resources` first reads the same input in a separate offline sandbox and prints a JSON array naming the options needed now.
3. The host checks identity and grants at launch. `run` gets only the required and selected resources. Write text to stdout. On failure, exit nonzero with a safe explanation on the last line of stderr.

| Channel | Purpose |
| --- | --- |
| `SOYO_IMAGE` | One authorized image. With the reference grant, `reference` can select `original` or `result` in this chat |
| `SOYO_OUT` | Ordered media attachments or one plain-text forward for the current chat |
| `SOYO_SEE` | Images for the model only. After a slow call, the chat model interprets them in a separate session without tools. Only its answer goes to the chat. |
| `SOYO_DATA` | Persistent storage for this tool, shared across calls when granted |
| `SOYO_CHAT_TYPE`, `SOYO_GROUP_ID`, `SOYO_USER_ID`, `SOYO_MENTION_IDS` | Verified context when identity access is granted |

### Sending a text card

Write a JSON array of strings to `$SOYO_OUT/forward.json` as the only output file. Leave `SOYO_SEE` empty.

```sh
printf '%s\n' '["Overview", "First entry", "Second entry"]' > "$SOYO_OUT/forward.json"
```

Each string becomes one text node, in order, even when the whole card is short. Use 1 to 50 nonblank strings of at most 1,000 Unicode code points each. Embedded line breaks stay inside a node. The host supplies the sender and destination. It sends the card directly and ends the reply without a model summary. The card text also supplies the background job result and the text checked in examples. You can leave stdout empty.

## Authority

The owner grants resources per unique tool in the private `grants.json`. Tool roots and local resource values stay in `config.json`. Missing required grants hide the tool. Extra grants expose nothing. Each launch, including background calls, rechecks authority. A process can use at most one login.

The host verifies the sender, action and value for protected commands. The tool validates its own identifiers and separates records by group and sender. Tool code cannot grant itself access.

Chat calls and trials use the same runner. Trials capture the output locally and use temporary data. Only reviewed changes within the owner's authority can be installed.

See the [tool guide](../tools/README.md) for runnable examples, current permissions and limits. The [operator guide](../README.md#tool-grants) covers configuration.
