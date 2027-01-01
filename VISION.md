# What soyo should become

soyo is a QQ group member who lives on a Mac, in the role of Soyo Nagasaki. She talks like a person, gets the memes, goes online, and watches Douyin and bilibili. She can also handle the serious work her owner gives her.

The reference is [madoka](https://github.com/majmadoka/madoka). Before making any change, ask one question: will the people chatting with her find her more human, more fun or more capable because of it? If you cannot say yes, leave it out.

## Only four modules

| Module | Its only job |
| --- | --- |
| `infra` | Sends and receives QQ messages. Connects AGY, Codex and Claude over one protocol (ACP) |
| `mind` | Persona, context, whether to speak and how. One main session per chat, with one extra session for a busy group. Runs one independent life session at a time and tidies memory at night |
| `memory` | Markdown entries, their index and the chat log, searched with `rg` |
| `capabilities` | Finds tools, enforces who may call them and limits what each process can access |

`cmd/soyo` only wires them together. There is no fifth module.

## Settled decisions

- **The model is in charge.** It decides what to say, whether to use a tool and whether to send a sticker. The program handles only transport, identity, permissions and delivery. It never uses rules or a second model to second-guess what she said.
- **Chats never wait for each other.** There is no global lock and no global queue. Another person who mentions her in a busy group can get a separate answer without taking over the original task. If the owner speaks in direct messages while she is busy, the current work moves to the background with its session, and she answers from a new one.
- **Each sentence is sent as soon as it is finished.** "Let me check" has to arrive right away, not together with the result.
- **The chat log is the only source of truth, and sessions are disposable.** Normally a chat continues in the same session. After a long silence, too much context, a persona change, a request from the owner to forget, or a failed resume, a new session starts from the persona, the memory index and the most recent messages.
- **Memory is Markdown files.** The index stays in the session, and the model looks up the details itself. People can open and edit the files directly. No database, no vector store.
- **She is not an encyclopedia.** When she meets a meme she does not know, she plays along or asks back, then looks it up later and writes an entry. She looks it up on the spot only when someone asks.
- **She can have time of her own.** When enabled, she chooses what to explore, make, publish or leave unfinished, and when to wake up. She keeps her core persona and can develop her own interests and habits.
- **Adding a feature means adding a folder to `tools/`.** Drop it in and it works from the next message. She can also develop tools in isolation, review and test them, then publish within existing grants. The owner can limit a specific job.
- **Changing her core takes two models and a way back.** Gemini Neon (xhigh) plans, Codex (high) builds, the program checks, the owner approves the exact candidate in private, and `scripts/run.sh` restores the old build if the new one does not hold up. Neither model stands in for the other.
- **The owner picks the model, per chat.** The program handles switching directly. With a backup Gemini login, it can temporarily use the second account or Codex when the primary quota runs out.
- **Runs only on a Mac.**

## Two hard lines

1. Only the owner can request shell commands or file changes through chat. The owner can separately enable an independent Codex session for her own work. This session can ask to prepare a core change. Only the owner can put it live. A session that reads a group never has a shell or file access itself. Only the owner can give it a task to hand to a background job. A member can flag a broken tool. A repair requires an independently reproduced failure on a public tool with known examples. New tools from her life session are public and offline. The development session receives no group messages or attachments. Its report goes to the owner in private. The owner's direct messages and their memories never reach a group.
2. When it is unclear whether a message was sent, it is not sent again.

## Out of scope

An admin web page, builds for other platforms, and retries or fallbacks for hypothetical risks.
