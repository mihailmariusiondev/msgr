---
name: msgr
description: "Use for any Facebook Messenger task: list or read chats and messages, search them, check Marketplace buyer chats, send, edit or unsend text, files or reactions, download attachments, mark read, mute or delete a chat, set a disappearing timer, create and manage groups (name, members, admins, leave), look people up, block them. The msgr CLI does it with no browser, so never open Messenger in Chrome, agent-browser or opencli for these."
---

Messenger through `msgr`, never a browser. `command -v msgr`; then `msgr --json doctor` (store, session, cooldown; offline, `--live` also connects). With `--json` every result is `{schema_version, ok, outcome, exit_code, data, error}` on stdout: read `data` for the payload. Exit 3 means not logged in and the owner Chrome profile holds no newer session (commands copy it from its files by themselves): open facebook.com once in the owner Chrome, or `msgr auth login --from-chrome`; never paste cookies. Read `msgr <command> --help` before using a flag.

## Read
`chats`, `messages` and `contacts` read only the local store, so they are instant and offline. The store holds what the last `sync` saw: when freshness matters, run `msgr --lock-wait 2m sync --once` first (one network run; with `sync --follow` already running the store is live, skip it). A read older than 5 minutes warns (stderr, or `warnings` in the envelope): a chat or message missing from a read usually just arrived after the last sync, so run `sync --once` before concluding it does not exist. `--read-only` refuses commands that write the store (`sync` writes it), so add it to reads only.

```sh
msgr --json chats list --unread
msgr chats show "<name>" --messages 20
msgr messages list --chat "<name>" --from-them --after 2026-01-31 --asc
msgr messages search "<text>" --chat "<name>"
msgr contacts search "<name>"
msgr media download <message-id> --chat "<name>" --output /abs/dir
```

- `<name>` takes a chat id, a name or a name fragment; an ambiguous one fails, pick with `--pick N`.
- Marketplace buyers are chats of kind `marketplace`, named `<buyer> · <listing title>`; `sync` fetches those folders itself. Reading never marks a chat read; only `send read --to <chat> --confirm` does (non-encrypted chats only) (the other side sees it, do it only when asked).
- A message request shows as `request: true` in `--json` (`chats list --requests` lists only those); `msgr chats accept <chat> --confirm` accepts it.

## Write
Every write is a preview until `--confirm`: run it without, check the recipient and the full text, then repeat with `--confirm`. A write to a third party needs the requester's go-ahead on that exact text.

```sh
msgr send text --to "<id or exact name>" --message "<text>" [--reply-to <message-id>]
msgr send file --to "<id or exact name>" --file /abs/photo.jpg --caption "<text>"   # caption: images and videos only
msgr send react <message-id> "<emoji>" --to "<chat>"
msgr send read --to "<chat>"                  # non-encrypted chats only
msgr group create --name "<name>" --member "<id or exact name>" --member "<id or exact name>" [--plain]
```

Managing chats (each a preview until `--confirm`; the chat is a positional here, unlike `messages list`):

```sh
msgr send edit <message-id> --to "<chat>" --message "<new text>"     # own text messages only
msgr send unsend <message-id> --to "<chat>"                           # own messages, for everyone
msgr send remove <message-id> --to "<chat>"                           # for you only; plain chats (an encrypted chat: exit 7)
msgr send location --to "<chat>" --lat 48.8584 --lng 2.2945 [--name "<place>"]   # encrypted chats
msgr chats mute "<chat>" --for 8h|forever ; msgr chats unmute "<chat>"   # plain chats; an encrypted chat: exit 7 (Meta ignores it)
msgr chats delete "<chat>"                                            # irreversible for this account; a group is left first; not Marketplace
msgr chats disappear "<chat>" --after 24h|off                         # encrypted one-to-one chats
msgr group info "<chat>" | rename "<chat>" --name "<n>" | add|remove "<chat>" --member "<id or exact name>" | leave "<chat>" | admin "<chat>" --member "<m>" [--revoke]
msgr contacts lookup "<name>"                                         # Meta's people search (ids for --to and --member)
msgr contacts block "<id or exact name>" ; msgr contacts unblock "<id or exact name>"
```

- `group info` on an encrypted group reads Meta live; on a plain group it shows what `sync` saw. Group names are 25 characters at most.
- A message you did not write cannot be edited or unsent (exit 2). `chats delete` and `group leave` cannot be undone from msgr: confirm the chat by id first.

- `--to` takes a Facebook id, a chat id or the exact chat name; a fragment is refused. A Facebook id works before a chat exists locally.
- Sends run one at a time, spaced 5-15 s (`--send-spacing`); keep that pace and never switch it off. Reads that hit Meta (`contacts lookup`, `media download`, `group info`) are one at a time too, 1-3 s apart: never fan them out or loop them.
- With `sync --follow` running, sends and `media download` go through its sockets; otherwise a send opens its own session. `--lock-wait` waits for a busy store instead of failing.
- `--reply-to` is not wired for non-encrypted chats (Marketplace, plain groups); the error says so.

## Exit codes
0 ok, 1 failed, 2 usage, 3 not logged in, 4 no such chat, 5 blocked (cooldown, read-only, store busy; `--json` errors carry `error.reason`), 6 sent but not confirmed, 7 not built yet (`history restore`).

- 6: the message may have landed. Read the chat (`msgr messages list --chat "<chat>" --from-me --limit 5`) before anything else; never resend blindly.
- 5 with a cooldown: a checkpoint, 429 or rate limit started a 12 h block on all network use. Stop, report it, never loop. `msgr cooldown` shows it; `msgr cooldown --clear` only after the account was cleared in the official app.

## Not here
Archive, mark as unread, pin, report, nicknames, themes, polls, group pictures and descriptions, voice and video calls, Facebook groups, posts, Marketplace listings and anything else outside chats still need a browser (`docs/COVERAGE.md` says which ones msgr could still get). Unofficial clients break Meta's terms: one slow action at a time, no bursts, no scripted retries.

## Traps

- Pipes: `set -o pipefail` first, or the exit code you see is the pipe's, not the CLI's. Never `| head -c N` on JSON (it cuts the envelope mid-object): use `--json | jq '...'` or the limit flag (`--limit N` on `messages list`).
- Exit codes: 0 ok, 1 failed, 2 usage, 3 not logged in, 4 no such chat, 5 blocked (cooldown, read-only, store busy), 6 sent but not confirmed, 7 not built yet. Trust the exit code, not the message text; `--json` errors carry `error.reason`.
- The chat is a flag, never a positional: `msgr messages list --chat "<name>" --limit 10` (`msgr messages list 1000011...` fails with `unknown command`), `msgr messages search "<text>" --chat "<name>"`. `chats show "<name>"` and `send text --to "<chat>" --message "<text>"` take it as shown.
- Writes preview until `--confirm`; exit 6 means sent but not confirmed: read the chat, never resend.
