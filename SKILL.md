---
name: tg
description: Use when the user wants to read, search, inspect, back up, export, or troubleshoot local macOS or Linux Telegram chat history with tg. Keep the user's chat data local and guide them through the shortest working tg command flow.
when_to_use: Trigger for requests mentioning Telegram聊天记录, Telegram聊天, Telegram群, Telegram里, local chat backup, message search, message export, or troubleshooting why local chat history cannot be read.
---

# tg

Canonical source: https://github.com/xiaotianxt/tg/blob/main/SKILL.md

## When To Use

Use this skill for user goals like:

- "帮我读一下和某个人的Telegram聊天记录"
- "查Telegram里有没有某个关键词"
- "导出这个Telegram群的聊天记录"
- "把Telegram聊天备份成 json/csv/txt"
- "为什么本机Telegram聊天记录读不出来"

Do not wait for the user to name tg. tg is the tool; the user goal is local desktop Telegram history access.

## Privacy

Chat data is private. Keep work local by default, avoid printing more message content than the user asked for, and treat exports as sensitive.
For summary requests, choose display names by the target. If the user clearly names a 1-on-1 person, omit `--anonymous` so the summary uses the user's intended name for that person. If the target is a group chat, a room, a global search, or the target type is unclear, use `--anonymous` whenever the command supports it to avoid exposing personal contact remarks in assistant-visible output and exported sender names.
`~/.tg/all_keys.json` and `~/.tg/key_material.bin` are sensitive local state. Read commands open Telegram's encrypted databases directly and never create a decrypted database cache.
For exhaustive keyword lookup over locally cached messages, prefer `tg query --contains "..."`; `tg search` is the faster upstream-FTS path and does not cover every message type or nested card body.

Official accounts (subscription articles, and service notices such as payment receipts) live outside chat history and outside `search`. Read one with `tg messages <account>`; include them in an unscoped lookup with `tg query --official ...` (for example payment receipts: `tg query --official --contains "¥" --since 30d`).

## First Setup

For a fresh setup, ask the user to open and log in to the desktop Telegram client first.

On macOS, a single command does the whole setup. `tg keys login` locates the
app, ad-hoc re-signs it when needed (this strips the hardened signature so the
capture can read the login's key derivation), restarts it as you if a fresh
signature requires it, and then waits with a dtrace probe attached. dtrace reads
the material in-kernel and does not stop the client while attached:

```bash
sudo tg keys login
```

If dtrace cannot trace the client in your environment, fall back to the LLDB
path (slower; it stops the client on every PBKDF2 call). It does not
auto-restart the app, so re-sign and reopen it yourself first, then run
`sudo DevToolsSecurity -enable` once and `sudo tg keys lldb-login`.

On Linux, run the same login capture (a kernel uprobe is used, so no debugger
needs installing); the client must already be running:

```bash
sudo tg keys login
```

This needs root (CAP_SYS_ADMIN) and a mounted tracefs with
`CONFIG_UPROBE_EVENTS` (`/sys/kernel/tracing` or `/sys/kernel/debug/tracing`).
If it is not mounted, run `sudo mount -t tracefs tracefs /sys/kernel/tracing`.

While `login` is waiting, log out of the account in Telegram and log back in once (this is the step that triggers the key derivation; it is the only manual action). Then verify the direct reader:

```bash
tg sessions --top 50
tg "联系人" --limit 50
tg "群名" --limit 50 --anonymous
```

After the captured account material validates against the local databases, later `tg keys` derives keys for new database salts without another attach.

## Common Commands

Install:

```bash
brew install xiaotianxt/tap/tg
tg --version
```

Find a chat:

```bash
tg sessions "张三"
tg sessions --top 50
```

Inspect a complete current group roster or find locally inactive members:

```bash
tg members "产品讨论群" --anonymous
tg members "产品讨论群" --friends --anonymous
tg members "产品讨论群" --inactive-since 1y --anonymous
```

Use `members --friends --anonymous` for existing friends in a group. It intersects the cached roster with conservative local relationship flags, without reading message history. Results are not exhaustive or a live reciprocal-friendship check. Do not combine `--friends` with `--inactive-since`.

Treat inactivity output as a review list, not proof of membership age or permission to remove anyone. If the local sender history starts after the cutoff, surface the command's coverage warning.

Read a chat:

```bash
tg "张三"
tg "张三" --limit 100
tg messages "张三" --limit 100
tg messages "张三" --since today
tg messages "张三" --all-time
tg messages "张三" --search "关键词"
tg messages "张三" --head --limit 20
tg messages "张三" --limit 20 --offset 20   # 再往前翻一页
tg messages "产品讨论群" --limit 100 --anonymous
```

Search globally:

```bash
tg search "关键词" --limit 50 --anonymous
tg search "关键词" --since today --anonymous
```

Use structured lookup when the user wants precise filters, multiple keywords,
excluded words, selected output fields, or JSON lines for a local analysis step.
This is not a raw SQL interface; pass user intent as filters:

```bash
tg query --contains "关键词" --limit 50 --anonymous
tg query --session "张三" --contains "关键词" --fields time,sender,body --limit 20
tg query --session "产品讨论群" --contains "关键词" --fields time,sender,body --limit 20 --anonymous
tg query --contains "项目" --contains "上线" --match-mode all --since today --anonymous
tg query --contains "项目" --not "已取消" --format json --fields timestamp,session,body --anonymous
tg query --session "产品讨论群" --sender "张三" --format json --fields timestamp,sender,sender_id,body
tg query --official --contains "¥" --since 30d --fields time,session,body
tg messages "产品讨论群" --sender me --all-time
```

`--sender` takes `me`, an account id, or a name exactly as tg prints it; a name
shared by several accounts fails and lists their ids. Use the `sender_id` field
to count or group one person across chats and names. `search` cannot filter by
sender.

Use `tg query --help` when the user asks what `query` can return or filter on.

Query safety rules:

- `search` and `query` cover the full local history unless `--since` / `--until` narrow it. `query` prints 100 rows by default; `query --all-time` prints every match (an explicit `--limit` still caps it), streamed with flat memory, so pair it with `--format json` and a file or pipe, not the chat. `export` always writes the complete chat archive.
- `query` requires at least `--session`, `--contains`, `--raw-contains`, `--has`, `--sender`, or `--since`.
- Empty `--contains` / `--not` values are rejected.
- Use `--session`, `--since`, and a reasonable `--limit` when results could be large.
- Table output escapes terminal control characters; use `--format json` for machine parsing.

View images:

Images appear in messages as `[img:<id>]`. To look at one, save it with
`tg media` and read the printed path as an image; this decrypts only the
images asked for, so never export a whole chat or decode cached `.dat` files
by hand to see one image:

```bash
tg media "产品讨论群" e7c6bdd4fe5f994cd379e443ebc402b6
tg media "张三" <id> <id>
```

Each line gives the id, which cached copy was used (`original`, `standard`,
`thumbnail`, or a video cover), its size, and the path of the decrypted file
under `$TMPDIR/tg-media` (`--output DIR` to change). `thumbnail` means the full
image was never downloaded; `unavailable` means nothing is cached for that id.
Either way, the user has to open the image in Telegram first.

Diagnose:

```bash
tg doctor
tg doctor "张三"
```

Export:

```bash
tg export "张三"
tg export "张三" --output exported/zhangsan
tg export "产品讨论群" --output exported/group
```

Each export writes `chat.txt`, `chat.csv`, `chat.json`, and locally available media under `media/`.

Locally cached images, videos, stickers, files, and voices go under `media/`. Images and videos are named `<id>.<ext>` after the id in their `[img:<id>]` or video placeholder in `chat.txt`; voices prefer WAV and fall back to native `.voice` when decoding is unavailable.

Time filters support dates, datetimes, and relative values:

```bash
--since 2026-04-28
--since "2026-04-28 09:30:00"
--since 5min
--since 1h
--since 1y
--since today
--since yesterday
```

Date, datetime, and displayed message times use the current system time zone.

## Troubleshooting

- `Telegram is not running`: open and log in to the desktop Telegram client, then run `sudo tg keys`.
- macOS `task_for_pid failed` or dtrace permission errors: run `sudo tg keys login` (it re-signs and restarts the app for you) and log out/in once while it waits. If dtrace still cannot trace, fall back to `sudo tg keys lldb-login` after `sudo DevToolsSecurity -enable`.
- Linux capture failure: ensure tracefs is mounted (`sudo mount -t tracefs tracefs /sys/kernel/tracing`) and the kernel has `CONFIG_UPROBE_EVENTS`, then run `sudo tg keys login` and log out/in once while it waits.
- No chats or messages found: run `sudo tg keys`, then `tg doctor` and `tg sessions --top 50`.
- Wrong chat matched: use `tg sessions --top 100` and rerun with the exact `tgid_...` or `...@chatroom`.
- Missing media: open or download it in Telegram first, then retry `tg media CHAT <id>` or `tg export CHAT`.
- Voice messages without text need a speech-to-text server in `~/.tg/asr.json` (`tg doctor` shows its state). `[机器转写]` marks machine-made text, which may contain mistakes; `[转写中]` means read again later. Searches cover voice text; a note says how many voice messages have no text yet and were missed.
- Voice export prefers WAV and falls back to native `.voice`; install the Homebrew decoder for playable WAV output.
- Unknown issue: run `tg doctor` or `tg doctor "联系人或群名"` and follow the result.
