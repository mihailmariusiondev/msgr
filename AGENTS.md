# msgr
Facebook Messenger from the terminal, no browser: LightSpeed for the inbox, Armadillo (Signal protocol) for end-to-end encrypted chats. Writes are previews until `--confirm`.

## Commands
| Task | Command |
|------|---------|
| Build | `make build` |
| Test | `make test` (offline) |
| Vet | `make vet` |
| Release tarball | `make dist` |
| Live pass | `tests/e2e/run.sh` (header lists the variables), throwaway accounts only |

## Runtime
- Go 1.26+, a C compiler (SQLite with FTS5). The Makefile sets `GOEXPERIMENT=jsonv2`, the `sqlite_fts5` tag and `-trimpath`; plain `go build` or `go install` fails.

## Gotchas
- Store: `$MSGR_STORE_DIR`, else `$XDG_DATA_HOME/msgr`, else `~/.local/share/msgr` (the old `$XDG_STATE_HOME/msgr` is moved there on first run unless a msgr process runs on it or `--read-only` is set; never merged); `--account NAME` uses `<store>/accounts/NAME`. One process per account (`LOCK`); `sync --follow` serves sends through `delegate.sock`.
- Session: `internal/chrome` reads the owner Chrome profile's Cookies file (`MSGR_CHROME_PROFILE`; no browser, no CDP); `app.WithSession` logs in from it once when the store has no session or Facebook says the cookies are dead, only for the same account with a different `xs`.
- A checkpoint, HTTP 429 or `rate-overlimit` starts a 12 h cooldown that stops all network use: never loop a live command, never retry a send (exit 6 means check by hand).
- The e2e scripts talk to Meta with throwaway accounts supplied through their own environment variables; they are not part of `make test`.
- `docs/ENDPOINTS.md` lists every endpoint used; update it with any protocol change.
