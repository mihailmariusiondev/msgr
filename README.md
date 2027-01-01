# msgr

Facebook Messenger from the terminal, with no browser. `msgr` speaks Meta's own protocols (LightSpeed for the inbox, Armadillo
over the Signal protocol for end-to-end encrypted chats) through [mautrix-meta's `messagix`](https://github.com/mautrix/meta) and
[whatsmeow](https://github.com/tulir/whatsmeow). Command shape and conventions follow [wacli](https://github.com/openclaw/wacli).

> msgr is an unofficial client and is not affiliated with Meta. It paces sends, stops on the first block and never retries a write blindly.

## Install

```sh
mise use -g github:mihailmariusiondev/msgr     # the Linux release binary
```

or build it:

```sh
git clone https://github.com/mihailmariusiondev/msgr.git && cd msgr
make install        # builds ./msgr and copies it to ~/.local/bin (PREFIX=... to change the root)
```

or take the Linux tarball from a release (`msgr-<version>-linux-amd64.tar.gz`). `go install ...@latest` does not work: go.mod needs a
`replace` for a fork of `imroc/req`, and `go install` refuses modules with `replace` directives. The Makefile also sets what the build
needs (`GOEXPERIMENT=jsonv2` for a mautrix dependency, the `sqlite_fts5` tag for message search, `CGO_CFLAGS=-Wno-error=missing-braces`
for the bundled SQLite) and builds with `-trimpath`. Needs Go 1.26+ and a C compiler.

## First run

```sh
msgr auth login --from-chrome   # or paste the c_user, xs, datr cookies of a logged-in facebook.com session
msgr sync --once         # inbox, contacts, encrypted chats
msgr chats list
msgr messages list --chat "Alice"
msgr send text --to "Alice" --message "hello"             # a preview
msgr send text --to "Alice" --message "hello" --confirm   # really sends
```

`auth login` takes a `Cookie:` header, a JSON export, or a pasted `Copy as cURL`, from stdin or `--cookie-file` (a file only you can read). `--cookies` also works, but its value shows in `ps` and your shell history.
`--from-chrome` reads them from the user's Chrome profile files on disk (`MSGR_CHROME_PROFILE`, default `~/.config/google-chrome`; no browser is started, no debugging port). Every network command does that by itself, once, when the store has no session or Facebook rejects the saved cookies, provided the profile holds a different `xs` of the same account; otherwise exit 3 says to open facebook.com once in the user's Chrome.
Only `c_user`, `xs`, `datr` (and `sb`, `wd`, `fr` if present) are kept, in `session.json` with mode 0600.

A new personal chat is end-to-end encrypted by default, so `--to <facebook id>` works even before the chat exists locally.
Messages sent before this device registered cannot be read (Meta only delivers newer ones); see `history restore`.

## Commands

```
msgr auth login | status [--check] | logout [--remote]
msgr sync [--once | --follow] [--idle-exit 30s] [--market-poll 5m]
msgr chats list [--unread] [--requests] [--query q] | show <chat> | accept <chat> [--confirm]
msgr chats mute <chat> [--for 8h|forever] | unmute <chat> | delete <chat> | disappear <chat> --after 24h|off [--confirm]
msgr messages list [--chat c] [--from-me|--from-them] [--after d] [--before d] | search <text> | show <id>
msgr send text --to c --message m [--reply-to id] [--confirm]
msgr send file --to c --file path [--caption t (images/videos)] [--as auto|document|audio|image|video] [--confirm]    # also non-encrypted chats (no --as there)
msgr send react <message-id> <emoji> --to c [--confirm]
msgr send read --to c [--confirm]                         # mark a non-encrypted chat (Marketplace, say) as read
msgr send edit <message-id> --to c --message m [--confirm]  # one of your own text messages
msgr send unsend <message-id> --to c [--confirm]          # one of your own messages, for everyone
msgr send remove <message-id> --to c [--confirm]          # hide a message for you only (plain chats)
msgr send location --to c --lat 48.8584 --lng 2.2945 [--name n] [--confirm]   # a map point, encrypted chats
msgr group create --name n --member id|name [--member ...] [--plain] [--confirm]    # end-to-end encrypted, or a plain one with --plain
msgr group info <chat> | rename <chat> --name n | add|remove <chat> --member id|name | leave <chat> | admin <chat> --member id|name [--revoke] [--confirm]
msgr contacts search <query> | lookup <query> | block <person> | unblock <person> [--confirm]
msgr media download <message-id> [--part 2] [--output path]   # --part: which file, when the message has several
msgr history restore            # not available yet (exit 7)
msgr doctor [--live]          # offline and write-free; --live also connects both sockets (--connect is the old name)
msgr cooldown [--clear]
```

Global flags: `--json`, `--account NAME`, `--store DIR`, `--read-only` (`MSGR_READONLY=1`), `--lock-wait`, `--timeout`, `--send-spacing 5s-15s` (0 turns pacing off), `--full`, `--debug`.
Writes are previews until `--confirm`.

With `--json` every outcome is one envelope on stdout, usage errors included: `{schema_version, ok, outcome, exit_code, data, error{code, message, retryable, write_happened, next_step}}`.
`data` is the command's payload (`sync --json` streams one `{"event":...}` line per stored message, then a one-line envelope); `error.code` is one of `usage, auth, not_found, blocked, cooling_down, upstream, local`
(exit 6 is `upstream` with outcome `unconfirmed`), `error.reason` tells a busy store from a block, and `write_happened` is `"unknown"` for exit 6. A one-letter slip in a command or flag comes back with the corrected command in `error.next_step`.
The list commands (`chats list`, `messages list|search`, `contacts search|lookup`) add `truncated` and `next_cursor` beside `data`: `truncated` is true when `--limit` left rows out, and `next_cursor` is always `null`, so raise `--limit`. `contacts lookup` says `null`: Meta does not tell whether more people match.
Failures that still have something to report (`auth status`, `doctor`) keep it in `data`. `doctor` exits 0, 3 (no session) or 5 (cooldown) and says what to run next in `data.next_command`.

Exit codes: 0 ok, 1 failed, 2 usage, 3 not logged in, 4 no such chat, 5 blocked (cooldown, read-only, store busy; `--json` errors carry a `reason`), 6 sent but not
confirmed (also when a block answers the write itself, the sync daemon stops answering mid-send, or Ctrl+C or a local error follows it: check by hand, never retry blindly), 7 not built yet.

## Marketplace

A Marketplace conversation (a buyer writing about a listing) is a chat of kind `marketplace`: listed, read, answered with text and files, and marked
read like any non-encrypted chat. Meta names it `<buyer> · <listing title>`, so `chats show` and `chats list --json` carry `listing_title`;
the price and listing id are not part of what Meta sends. Marketplace threads live in folders the Messenger page does not list (and the seller's
socket is not told about their messages), so `sync` asks for them itself at start and `sync --follow` again every `--market-poll` (default 5 min, 0 = start only).
Replies to a message (`--reply-to`) and reactions are not wired for non-encrypted chats; files go through Meta's upload endpoint (a re-encoded copy comes back on download).
msgr never lists, edits or deletes a listing, and `chats delete` refuses a Marketplace chat (Messenger only archives those): use the chat menu in Messenger.

## Message requests

A group created by someone with no relation to a member (not a friend, no earlier chat) is, for that member, a message request: Meta files it under Requests
(it can say "Spam") and holds the group's encrypted messages until it is accepted. `sync` reads that folder too: `chats list` marks such a chat `request` (`request: true` in
`--json`; `chats list --requests` shows only those), and `msgr chats accept <chat>` accepts it (a preview unless `--confirm`; the exact name or id, like a send). Messages sent before the account's current encrypted-chat device existed are not recovered.
`msgr group create` warns in its preview when a member has no stored chat with you, since that member will get a request.

## Store

`$MSGR_STORE_DIR`, else `$XDG_DATA_HOME/msgr`, else `~/.local/share/msgr` (`--account NAME` uses `<store>/accounts/NAME`). Mode 0700 / 0600.

Up to 0.1.5 the default was `$XDG_STATE_HOME/msgr` (`~/.local/state/msgr`). The first run of a newer version moves that directory to the new place; if both exist it stops and asks you to remove one, it never merges. It also refuses to move while a msgr process is running on the store (stop it first), and with `--read-only` / `MSGR_READONLY=1` it moves nothing and reads the old store where it is.

- `session.json`: cookies, account id, encrypted-chat device id, reusable client state (valid 24 h).
- `device.db`: Signal keys and sessions (whatsmeow `sqlstore`).
- `messages.db`: chats, messages (FTS5), contacts, reactions, cooldown and send-pacing state.
- Outside the store, `~/.local/state/cli-session/counts/facebook.json` (`facebook.NAME.json` for a named account): one row per request, shared with other programs that ask Facebook with the same account; msgr counts and holds no cap.
- `LOCK`, `delegate.sock`: one process per account; `sync --follow` serves `send` and `media download` through its open sockets.

Reads (`chats`, `messages`, `contacts`) hit only the local store and work offline, also while `sync --follow` runs. They never fetch: a message that reached Meta after the last `sync` is not in the store yet, so a chat can look missing. `sync` stamps the time it ran; a read older than 5 minutes warns on stderr (the `warnings` array of the `--json` envelope), and `doctor` shows `last sync`. Run `msgr sync --once` first when freshness matters.

## Safety

- Sends are spaced by a random 5-15 s (`--send-spacing`), one at a time, never retried blindly (exit 6).
- Every other network request (`contacts lookup`, `media download`, `group info`, `send read`, `chats accept`, the Marketplace polls, and the background name lookup for a stranger who writes first) waits in the same single line: one at a time, a random 1-3 s after the last request of any kind. At most 20 background lookups wait; a burst of unknown senders drops the rest and asks again when they next write.
- A checkpoint, challenge, consent wall, suspension, HTTP 429 or `rate-overlimit` starts a **12 h cooldown** that stops all network use. On a write that had left it is exit 6, not 5: it may have landed.
  Resolve it in the official app, then `msgr cooldown --clear`.
- A restart reuses cached client state for 24 h instead of reloading the Messenger page.
- `auth logout` only deletes `session.json`; `device.db` stays, so the next `auth login` reuses the same encrypted-chat device instead of registering another one at Meta.
  `--remote` also removes that device at Meta (and `device.db`), which can end the browser's Facebook session (the cookies are shared), so it is opt-in; it is refused during a cooldown and keeps the files if Meta does not confirm.
- Both sockets give up after 5 failed reconnects, or at once on a block, and the sync daemon exits (exit 5, cooldown started) when a delegated send trips the cooldown.
- `send --to` takes a Facebook id or the exact chat name; a fragment is refused (reads still accept fragments).

## Status

The opt-in live pass (`tests/e2e/run.sh`) covers: encrypted text, document, image, video and audio round
trips (byte-identical downloads, also through the daemon with relative paths), reactions (also taking them back), replies,
exit 6 on a delegated send that outlives `--timeout`, forced cooldown, `auth status --check` against a broken cookie, local logout
keeping the device, restart from saved state and from a state older than 24 h (the page is reloaded). Plain (not encrypted)
groups: listed as a group with its name (also when it is created while the daemon runs), text, reactions
(and taking them back) in both directions, documents and videos sent by the web client download correctly (a video is re-encoded by
Meta, so its bytes differ from the original), `--reply-to` and file sends are refused with a clear error. Fault injection (needs
passwordless sudo, `E2E_FAULT=1`, nothing reaches Meta): a daemon whose network is cut gives up after 5 failed reconnects (exit 1, no
cooldown), and a real HTTP 429 on the Messenger page starts the 12 h cooldown (exit 5), after which sends and sync are refused and Meta
saw exactly one request. See [docs/ENDPOINTS.md](docs/ENDPOINTS.md) for every endpoint used.

Encrypted groups: `msgr group create` makes one (whatsmeow's group IQ on the E2EE socket), and members learn of it from the join event.
The live pass covers creation, text, reactions in both directions, replies and documents with a byte-identical download; the Messenger web client lists the group. Group creation can be only partly established on Meta's side, so run live passes against accounts set aside for testing.

Marketplace: the thread arrives as kind `marketplace` on both sides, with its listing title; text, images and the mark-read call work in both directions (a downloaded image is Meta's re-encoded copy);
the seller side learns of new messages from the folder fetch, not from the socket.

Chat management: `send edit` and `send unsend` in an
encrypted chat, an encrypted group and a plain group (the other side's store shows the new text, or no message); `send remove` and `chats mute|unmute`
in a plain group (Meta answers with the new mute setting; an encrypted chat accepts the mute task and ignores it, so msgr refuses it, exit 7);
`group create --plain`, `rename`, `add`, `remove`, `admin [--revoke]`, `leave` and `chats delete` in a plain group and in an encrypted group (`group info` reads the new name, members and admin flag from Meta); `group info`; `contacts lookup`, `block` and `unblock` (the lookup
flags the person as blocked); `chats disappear` on an encrypted one-to-one chat (the other side receives the new timer); `send location` (the other side stores the point). A group description and an encrypted group's picture are refused by Meta (HTTP 500 and 401).
`docs/COVERAGE.md` lists every Messenger feature against its command.

Not covered by the live pass: voice notes (audio is sent as an audio file,
not flagged as push-to-talk), TemporaryBan and the other socket-level ban events (offline tests only), mark-read of encrypted chats (refused), and the
seller side's read mark at Meta (the same call was checked on the buyer side: Meta's watermark moved to the last message).

## Develop

```sh
make test          # offline suite, no network
NAME_A=... NAME_B=... COOKIES_A=... COOKIES_B=... tests/e2e/run.sh   # opt-in live pass; NAME_C/COOKIES_C/GROUP, E2E_FAULT=1 add groups and fault injection (see the header of the script); E2E_DIR keeps the devices between runs, the default is a fresh private temp dir
```

## Licence

AGPL-3.0-or-later, because it links mautrix-meta (AGPL-3.0-or-later). The store lock follows wacli (MIT, (c) 2026 Peter Steinberger); its notice is in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
