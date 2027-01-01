# msgr
Facebook Messenger from the terminal, no browser: LightSpeed for the inbox, Armadillo (Signal protocol) for end-to-end encrypted chats. Writes are previews until `--confirm`.
Skill: `skill/SKILL.md`

## Commands
| Task | Command |
|------|---------|
| Build | `make build` |
| Test | `make test` (offline) |
| Vet | `make vet` |
| Release tarball | `make dist`; mise installs it from a GitHub release |
| Live pass | `tests/e2e/run.sh` (opt-in; the header lists the variables) |

## Runtime
- Go 1.26+, a C compiler (SQLite with FTS5). The Makefile sets `GOEXPERIMENT=jsonv2`, the `sqlite_fts5` tag and `-trimpath`; plain `go build` or `go install` fails.

## Gotchas
- Store: `$MSGR_STORE_DIR`, else `$XDG_DATA_HOME/msgr`, else `~/.local/share/msgr` (the old `$XDG_STATE_HOME/msgr` is moved there on first run unless a msgr process runs on it or `--read-only` is set; never merged); `--account NAME` uses `<store>/accounts/NAME`. One process per account (`LOCK`); `sync --follow` serves sends through `delegate.sock`.
- Count: every turn adds one request to the account's shared count (`~/.local/state/cli-session/counts/facebook[.NAME].json`, cli-session's format); counted only, msgr holds no cap. One that cannot be written stops the request.
- Session: `internal/chrome` reads the user's Chrome profile Cookies file (`MSGR_CHROME_PROFILE`); `app.WithSession` logs in from it once when the store has no session or Facebook says the cookies are dead, only for the same account with a different `xs`.
- A checkpoint, HTTP 429 or `rate-overlimit` starts a 12 h cooldown that stops all network use: never loop a live command, never retry a send (exit 6 means check by hand).
- The e2e scripts talk to Meta; they are not part of `make test`.
- `docs/ENDPOINTS.md` lists every endpoint used; update it with any protocol change.
