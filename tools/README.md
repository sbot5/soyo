# How to add a tool

A tool is a folder. Put it in any directory listed under `tools` in `config.json` and she can use it from the next message. There is no Go code to change and nothing to restart.

```
dice/
  tool.json   its name, when to use it, its parameters and who may use it
  run         an executable, written in any language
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
- A run is stopped after 90 seconds, along with any child processes it started.

| Environment variable | Purpose |
| --- | --- |
| `SOYO_OUT` | A temporary folder. Images, `.wav` and `.mp3` files put here are sent straight to the chat |
| `SOYO_SEE` | A temporary folder. Images put here are shown only to her. Each can be at most 10,000 bytes, but there can be several |

Variables under `env` in `config.json` are passed in as well. Keep local paths and secrets there, never in the tool.

Tools have no test files. Run it once by hand and look at what comes out.
