#!/usr/bin/env bash
# Live end-to-end pass of every msgr command between two throwaway Messenger accounts (A and B).
# It talks to Meta. It is NOT part of `make test`. Never point it at an account you care about.
#
#   NAME_A="<display name of A>" NAME_B="<display name of B>" \
#   COOKIES_A=a.json COOKIES_B=b.json MSGR_BIN=./msgr tests/e2e/run.sh
#
# Needs jq and sqlite3. NAME_A / NAME_B are the names the OTHER account sees (the chat names).
#
# Optional parts (each is skipped, and says so, when its variables are missing):
#   NAME_C, COOKIES_C, GROUP  a third throwaway account C and the name of a plain (not encrypted) group that A, B and C all belong to
#                             and C has accepted (msgr cannot create groups: make it in a browser, e.g. "E2E Trio").
#   ffmpeg on PATH            video and audio uploads (a 3 s test clip and tone are generated).
#   E2E_REMOTE_LOGOUT=0       keep B's device at Meta (default 1 runs the `logout --remote` rows, which end B's web session)
#   E2E_FAULT=1               fault injection with passwordless sudo: cut the network of a running daemon (nft, by cgroup) and answer
#                             the Messenger page with a real HTTP 429 (a network namespace with a local TLS server); nothing reaches Meta.
# Pacing: msgr itself waits 5-15 s between sends; the script runs one command at a time, keeps both sockets open with
# `sync --follow` for most of the run (few reconnects), and stops at the first exit code 5 that is not expected
# (cooldown / checkpoint / rate limit), so a challenge is never retried. The stores in $E2E_DIR/state survive between runs
# (a local logout keeps the encrypted-chat device), so a second run reuses the devices.
set -u
umask 077   # cookies and Signal keys live under $DIR
BIN=$(realpath "${MSGR_BIN:-msgr}" 2>/dev/null || command -v "${MSGR_BIN:-msgr}")
DIR=${E2E_DIR:-$(mktemp -d)}   # unpredictable and 0700 unless you pass E2E_DIR (keep it to reuse the devices between runs)
mkdir -p "$DIR" && chmod 700 "$DIR" && [ "$(stat -c %u "$DIR")" = "$(id -u)" ] || { echo "E2E_DIR must be a directory you own" >&2; exit 2; }
: "${COOKIES_A:?cookie file of account A}" "${COOKIES_B:?cookie file of account B}" "${NAME_A:?display name of account A}" "${NAME_B:?display name of account B}"
NAME_C=${NAME_C:-} COOKIES_C=${COOKIES_C:-} GROUP=${GROUP:-}
export MSGR_STORE_DIR=$DIR/state
LOG=$DIR/output.txt SUMMARY=$DIR/summary.md
mkdir -p "$DIR/dl"; : >"$LOG"; : >"$SUMMARY"; rm -rf "$DIR/dl"/* "$DIR/scratch" "$DIR/rel" "$DIR/dl-rel"; : >"$DIR/follow-a.log"; : >"$DIR/follow-b.log"
TOK=$(date +%s)
pass=0 fail=0
a() { "$BIN" --account a "$@"; }
b() { "$BIN" --account b "$@"; }
c() { "$BIN" --account c "$@"; }
dba() { echo "$MSGR_STORE_DIR/accounts/a/messages.db"; }
skip() { printf '| %s | | SKIP | %s |\n' "$1" "$2" >>"$SUMMARY"; printf 'SKIP %s (%s)\n' "$1" "$2" | tee -a "$LOG"; }

# t TITLE EXPECTED_EXIT_REGEX REGEX cmd...   run, log, judge by exit code (regex, e.g. "3|1") and a regex over the output
t() {
  local title=$1 want=$2 re=$3; shift 3
  printf '\n=== %s\n$ %s\n' "$title" "$*" | tee -a "$LOG"
  OUT=$("$@" 2>&1); RC=$?
  printf '%s\n[exit %s]\n' "$OUT" "$RC" | tee -a "$LOG" >/dev/null
  local ev ok=1
  ev=$(printf '%s' "$OUT" | grep -aEm1 -- "$re" | cut -c1-110)
  [[ "$RC" =~ ^($want)$ ]] && [ -n "$ev" ] || ok=0
  if [ $ok = 1 ]; then pass=$((pass+1)); res=PASS; else fail=$((fail+1)); res=FAIL; fi
  printf '| %s | `%s` | %s | exit %s: %s |\n' "$title" "${*#"$BIN" }" "$res" "$RC" "${ev:-NO MATCH for /$re/}" >>"$SUMMARY"
  printf '%s %s (exit %s)\n' "$res" "$title" "$RC" | tee -a "$LOG"
  if [ "$RC" = 5 ] && [ "$want" != 5 ] && [[ "$want" != *5* ]]; then echo "STOP: exit 5 (blocked) - not retrying" | tee -a "$LOG"; finish 5; fi
}
# chk TITLE EVIDENCE cmd...   a pass/fail row from a shell condition
chk() {
  local title=$1 ev=$2; shift 2
  if "$@"; then pass=$((pass+1)); res=PASS; else fail=$((fail+1)); res=FAIL; fi
  printf '| %s | | %s | %s |\n' "$title" "$res" "$ev" >>"$SUMMARY"; printf '%s %s\n' "$res" "$title" | tee -a "$LOG"
}
# tw TITLE REGEX cmd...   like t (exit 0) but polls up to 60 s for the regex (live events take a moment to arrive)
tw() {
  local title=$1 re=$2; shift 2
  for _ in $(seq 20); do "$@" 2>&1 | grep -aEq -- "$re" && break; sleep 3; done
  t "$title" 0 "$re" "$@"
}
finish() {
  { echo; echo "## Summary: $pass passed, $fail failed"; echo; echo '| step | command | result | evidence |'; echo '|---|---|---|---|'; cat "$SUMMARY"; } >"$DIR/summary.final.md"
  cat "$DIR/summary.final.md" | tee -a "$LOG"
  for p in "${DPID_A:-}" "${DPID_B:-}" "${DPID_C:-}"; do [ -n "$p" ] && kill "$p" 2>/dev/null; done
  exit "${1:-$([ "$fail" = 0 ] && echo 0 || echo 1)}"
}
# idof ACCT CHATNAME BODY -> id of the newest message with exactly this body (empty if not stored yet)
idof() { "$BIN" --account "$1" --json messages list --chat "$2" --limit 40 2>/dev/null | jq -r --arg b "$3" '[.data[]|select(.body==$b)][0].id // empty'; }
waitid() { local i; for _ in $(seq 20); do i=$(idof "$@"); [ -n "$i" ] && { echo "$i"; return; }; sleep 3; done; }
start_daemon() { # a|b
  timeout 1800 "$BIN" --account "$1" sync --follow >>"$DIR/follow-$1.log" 2>&1 &
  eval "DPID_$(echo "$1" | tr a-z A-Z)=$!"
  for _ in $(seq 90); do [ -S "$MSGR_STORE_DIR/accounts/$1/delegate.sock" ] && return; sleep 1; done
}
sync_once() { "$BIN" --account "$1" sync --once --idle-exit 8s >/dev/null 2>&1; }

# ---- auth -----------------------------------------------------------------------------------------------
t "version" 0 "msgr version" "$BIN" --version
t "auth status, before login" 3 "not logged in" a auth status
t "auth login A (cookie file)" 0 "Logged in as" a auth login --cookie-file "$COOKIES_A"
t "auth login B (stdin, curl format)" 0 "Logged in as" bash -c "printf \"curl 'https://www.facebook.com/messages' -H 'cookie: %s'\" \"\$(jq -r 'to_entries|map(.key+\"=\"+.value)|join(\"; \")' '$COOKIES_B')\" | '$BIN' --account b auth login"
t "auth status A" 0 "Logged in as" a auth status
t "auth status --json A" 0 '"logged_in": true' a --json auth status
DEV_A=$(a --json auth status | jq -r .data.wa_device_id); DEV_B=$(b --json auth status | jq -r .data.wa_device_id)
t "auth status --check A (asks Facebook)" 0 "Facebook accepts the session: yes" a auth status --check
t "auth status --check B (asks Facebook)" 0 "Facebook accepts the session: yes" b auth status --check
t "doctor A (offline)" 0 "ok +session" a doctor
t "doctor --connect B (both sockets)" 0 "ok +connect" b doctor --connect
t "cooldown (none)" 0 "No cooldown" a cooldown
t "cooldown --json has no until when idle" 0 '"active": false' a --json cooldown
chk "cooldown --json omits until" "no until key" bash -c "! '$BIN' --account a --json cooldown | grep -q until"

# ---- sync + read side -----------------------------------------------------------------------------------
t "sync --once A" 0 "connected as" a sync --once --idle-exit 8s
t "sync --once B" 0 "connected as" b sync --once --idle-exit 8s
t "chats list A (sees B)" 0 "$NAME_B" a chats list
t "contacts search A" 0 "$NAME_B" a contacts search "${NAME_B%% *}"
t "contacts search --json" 0 "\"name\": \"$NAME_B\"" a --json contacts search "${NAME_B##* }"
t "messages search, blank query is empty not an error" 0 "TIME" a messages search "   "

# ---- auth status --check must not trust the cached state -------------------------------------------------
J=$(a --json auth status)
chk "A now holds a cached state (the case the first review found masked)" "cached_state: $(jq -r .data.cached_state <<<"$J")" [ "$(jq -r .data.cached_state <<<"$J")" = true ]
t "auth status --check A with cached state" 0 '"valid": true' a --json auth status --check
SCR=$DIR/scratch; mkdir -p "$SCR"; cp "$MSGR_STORE_DIR"/accounts/a/{session.json,device.db,messages.db} "$SCR/"
jq '.cookies.xs="e2e-broken-cookie"' "$SCR/session.json" >"$SCR/s.tmp" && mv "$SCR/s.tmp" "$SCR/session.json"; chmod 600 "$SCR/session.json"
chk "scratch copy still holds the cached state" "state present" jq -e '.state' "$SCR/session.json" >/dev/null
t "auth status --check with a deliberately broken cookie copy must fail" "1|3" '"valid": false' "$BIN" --store "$SCR" --json auth status --check
rm -rf "$SCR"

# ---- text on own connections: preview, real, restart from saved state -------------------------------------
t "send text A->B without --confirm (preview)" 0 "Nothing was sent" a send text --to "$NAME_B" --message "e2e preview $TOK"
t "send text to a name fragment is refused (exact name or id only)" 4 "exact name" a send text --to "${NAME_B%% *}" --message "e2e fragment $TOK" --confirm
t "send text with an empty --to is refused" 4 "exact name" a send text --to "" --message "e2e empty $TOK" --confirm
t "send text A->B --confirm" 0 "Sent \(" a send text --to "$NAME_B" --message "e2e text $TOK" --confirm
t "B syncs and lists A's text, not the preview" 0 "e2e text $TOK" bash -c "'$BIN' --account b sync --once --idle-exit 8s >/dev/null 2>&1; '$BIN' --account b messages list --chat '$NAME_A'"
chk "B never received the previewed text" "no preview in B's store" bash -c "! '$BIN' --account b messages list --chat '$NAME_A' | grep -q 'e2e preview $TOK'"
t "B messages search (FTS5)" 0 "e2e text $TOK" b messages search "text $TOK"
ID1=$(idof b "$NAME_A" "e2e text $TOK")
t "B messages show <id>" 0 "e2e text $TOK" b messages show "$ID1"
t "B chats show" 0 "Encrypted: true" b chats show "$NAME_A"
t "B chats list --unread" 0 "$NAME_A" b chats list --unread
t "B messages list --json --from-them" 0 '"from_me": false' b --json messages list --chat "$NAME_A" --from-them
t "B replies on its own connection" 0 "Sent \(" b send text --to "$NAME_A" --message "e2e reply $TOK" --confirm
t "A syncs and reads B's reply" 0 "e2e reply $TOK" bash -c "'$BIN' --account a sync --once --idle-exit 8s >/dev/null 2>&1; '$BIN' --account a messages list --chat '$NAME_B'"
t "A restarts from saved state and sends again" 0 "Sent \(" a --debug send text --to "$NAME_B" --message "e2e after restart $TOK" --confirm
grep -aq "Loaded state" <<<"$OUT" && chk "restart used cached state" "'Loaded state' in the debug log" true || chk "restart used cached state" "no 'Loaded state'" false

# a cached state older than 24 h must be refetched (the age is the Timestamp inside the saved state, not saved_at)
SA=$MSGR_STORE_DIR/accounts/a/session.json
jq --arg t "$(date -d '25 hours ago' -Iseconds)" '.state.Timestamp=$t' "$SA" >"$SA.tmp" && mv "$SA.tmp" "$SA" && chmod 600 "$SA"
t "a state older than 24 h is dropped and the Messenger page reloaded" 0 "cached state unusable" a --debug sync --once --idle-exit 8s
chk "...and the client reconnected and renewed the state" "Timestamp $(jq -r .state.Timestamp "$SA")" bash -c "[ \$(date -d \"\$(jq -r .state.Timestamp '$SA')\" +%s) -gt \$(date -d '1 hour ago' +%s) ]"
t "A still sends after the refetch" 0 "Sent \(" a send text --to "$NAME_B" --message "e2e after refetch $TOK" --confirm

# ---- daemons: both accounts keep their sockets open, sends are delegated ---------------------------------
start_daemon a; start_daemon b
t "doctor A sees the daemon" 0 "running" a doctor
t "second sync is refused while the daemon holds the lock" 5 "locked|busy" a sync --once
t "the refusal says why in --json (busy)" 5 '"reason": "busy"' a --json sync --once
t "--lock-wait gives up after the wait, still exit 5" 5 "locked" a --lock-wait 2s sync --once
t "doctor --connect says it is skipped while the daemon runs" 0 "skipped" a doctor --connect
t "send text through the daemon" 0 "Sent \(sync daemon\)" a send text --to "$NAME_B" --message "e2e via daemon $TOK" --confirm
VIA_A=$(waitid a "$NAME_B" "e2e via daemon $TOK")
t "send --json through the daemon" 0 '"via_daemon": true' a --json send text --to "$NAME_B" --message "e2e json $TOK" --confirm
chk "send --json is valid JSON with sent=true" "$(jq -c '.data|{sent,via_daemon}' <<<"$OUT" 2>/dev/null)" jq -e '.data.sent==true and .data.id!=""' <<<"$OUT"
tw "B's daemon stores A's texts live, no sync needed" "e2e json $TOK" b messages list --chat "$NAME_A" --limit 10
VIA=$(waitid b "$NAME_A" "e2e via daemon $TOK"); JSONID=$(waitid b "$NAME_A" "e2e json $TOK")
chk "B's daemon printed the message live" "follow-b.log has it" grep -aq "e2e json $TOK" "$DIR/follow-b.log"

# files: relative paths must work through the daemon, forced type and display name, captions
mkdir -p "$DIR/rel"; DOC=e2e-doc-$TOK.txt; printf 'msgr e2e document %s\n' "$TOK" >"$DIR/rel/$DOC"
PNG=e2e-img-$TOK.png; base64 -d >"$DIR/rel/$PNG" <<<"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
t "send file with a RELATIVE path through the daemon (document)" 0 "Sent \(sync daemon\)" bash -c "cd '$DIR/rel' && '$BIN' --account a send file --to '$NAME_B' --file './$DOC' --confirm"
t "send file (image) with a caption, relative path" 0 "Sent \(sync daemon\)" bash -c "cd '$DIR/rel' && '$BIN' --account a send file --to '$NAME_B' --file '$PNG' --caption 'e2e image $TOK' --confirm"
t "send file --as document --filename (image forced to a document)" 0 "Sent \(sync daemon\)" bash -c "cd '$DIR/rel' && '$BIN' --account a send file --to '$NAME_B' --file '$PNG' --as document --filename 'custom-$TOK.bin' --confirm"
t "send file that does not exist is refused before any wait" 1 "no such file" a send file --to "$NAME_B" --file "/nonexistent-$TOK.png" --confirm
t "send file with a bad --as is refused" 1 "unknown --as" a send file --to "$NAME_B" --file "$DIR/rel/$DOC" --as gif --confirm
tw "B lists the document, image and forced document" "custom-$TOK.bin" b --json messages list --chat "$NAME_A" --limit 10
J=$(b --json messages list --chat "$NAME_A" --limit 12)
DOCID=$(jq -r '[.data[]|select(.kind=="document" and .media.name=="'"$DOC"'")][0].id' <<<"$J"); IMGID=$(jq -r '[.data[]|select(.kind=="image")][0].id' <<<"$J"); FORCEDID=$(jq -r '[.data[]|select(.media.name=="custom-'"$TOK"'.bin")][0].id' <<<"$J")
chk "forced document has kind document and the chosen name" "kind $(jq -r '[.data[]|select(.media.name=="custom-'"$TOK"'.bin")][0].kind' <<<"$J")" jq -e '[.data[]|select(.media.name=="custom-'"$TOK"'.bin" and .kind=="document")]|length==1' <<<"$J"
# delegated media download with a relative --output (B's daemon runs elsewhere)
t "B media download through its daemon, relative --output dir (document)" 0 "Saved [0-9]+ bytes" bash -c "cd '$DIR' && '$BIN' --account b media download '$DOCID' --output dl-rel/"
chk "document bytes identical" "cmp equal" cmp -s "$DIR/rel/$DOC" "$DIR/dl-rel/$DOC"
t "B media download (image) to a relative file name" 0 "Saved [0-9]+ bytes" bash -c "cd '$DIR' && '$BIN' --account b media download '$IMGID' --output dl-rel/img.png"
chk "image bytes identical" "cmp equal" cmp -s "$DIR/rel/$PNG" "$DIR/dl-rel/img.png"
t "B media download of the forced document keeps the chosen name" 0 "custom-$TOK.bin" b media download "$FORCEDID" --output "$DIR/dl/"
t "media download honours --read-only" 5 "read-only" b --read-only media download "$IMGID"

# replies: to their message and to our own
t "B sends a plain text for the reply test (daemon)" 0 "Sent \(sync daemon\)" b send text --to "$NAME_A" --message "e2e b-msg $TOK" --confirm
BM=$(waitid a "$NAME_B" "e2e b-msg $TOK"); AM=$(waitid a "$NAME_B" "e2e via daemon $TOK")
t "--reply-to their message" 0 "Sent \(sync daemon\)" a send text --to "$NAME_B" --message "e2e reply-theirs $TOK" --reply-to "$BM" --confirm
t "--reply-to our own message" 0 "Sent \(sync daemon\)" a send text --to "$NAME_B" --message "e2e reply-own $TOK" --reply-to "$AM" --confirm
t "--reply-to an unknown message is refused" 4 "not in the local store" a send text --to "$NAME_B" --message "e2e reply-none $TOK" --reply-to 123456 --confirm
RT=$(waitid b "$NAME_A" "e2e reply-theirs $TOK"); RO=$(waitid b "$NAME_A" "e2e reply-own $TOK")
chk "B sees the quote of its own message" "reply_to=$(b --json messages show "$RT" | jq -r .data.reply_to) want $BM" [ "$(b --json messages show "$RT" | jq -r .data.reply_to)" = "$BM" ]
chk "B sees the quote of A's earlier message" "reply_to=$(b --json messages show "$RO" | jq -r .data.reply_to) want $VIA" [ "$(b --json messages show "$RO" | jq -r .data.reply_to)" = "$VIA" ]

# reactions: add, replace, remove, both directions
t "send react B->A (preview)" 0 "Nothing was sent" b send react "$VIA" "👍" --to "$NAME_A"
t "send react B->A --confirm" 0 "Sent \(sync daemon\)" b send react "$VIA" "👍" --to "$NAME_A" --confirm
tw "A's daemon shows B's reaction" "e2e via daemon $TOK +👍" a messages list --chat "$NAME_B" --limit 12
t "reaction removal (empty emoji) B->A" 0 "Sent \(sync daemon\)" b send react "$VIA" "" --to "$NAME_A" --confirm
for _ in $(seq 15); do a messages list --chat "$NAME_B" --limit 12 | grep -a "e2e via daemon $TOK" | grep -q "👍" || break; sleep 3; done
chk "A no longer sees the removed reaction" "line without the emoji" bash -c "! '$BIN' --account a messages list --chat '$NAME_B' --limit 12 | grep -a 'e2e via daemon $TOK' | grep -q '👍'"
REPLY_ID=$(waitid a "$NAME_B" "e2e reply $TOK")
t "send react A->B through the daemon" 0 "Sent \(sync daemon\)" a send react "$REPLY_ID" "❤" --to "$NAME_B" --confirm
tw "B shows A's reaction" "e2e reply $TOK +❤" b messages list --chat "$NAME_A" --limit 14

# filters on the local store
J=$(a --json messages list --chat "$NAME_B" --from-me --asc --limit 40)
T1=$(jq -r '[.data[]|select(.body=="e2e via daemon '"$TOK"'")][0].time' <<<"$J"); T1=$(date -d "$T1 + 1 second" -Iseconds); T2=$(jq -r '[.data[]|select(.body=="e2e reply-own '"$TOK"'")][0].time' <<<"$J")
t "messages list --after (excludes the earlier message)" 0 "e2e reply-own $TOK" a messages list --chat "$NAME_B" --from-me --after "$T1" --limit 40
chk "--after $T1 (one second past the first message) leaves it out" "no 'e2e via daemon' row" bash -c "! '$BIN' --account a messages list --chat '$NAME_B' --from-me --after '$T1' --limit 40 | grep -q 'e2e via daemon $TOK'"
t "messages list --before (keeps the earlier message)" 0 "e2e via daemon $TOK" a messages list --chat "$NAME_B" --from-me --before "$T2" --limit 40
chk "--before $T2 (the second message) leaves it out" "no 'reply-own' row" bash -c "! '$BIN' --account a messages list --chat '$NAME_B' --from-me --before '$T2' --limit 40 | grep -q 'e2e reply-own $TOK'"
t "messages list --after with a bad time is a usage error" 2 "after" a messages list --after notatime

# real ambiguity: a second chat with the same name (older), then --pick
sqlite3 "$(dba)" "INSERT INTO chats(id,jid,kind,e2ee,name,last_ts) VALUES('99999999','99999999@msgr','dm',1,'$NAME_B',1)"
t "two chats with one name: the send is refused and lists both" 4 "matches several chats" a send text --to "$NAME_B" --message "e2e ambiguous $TOK" --confirm
t "ambiguous send preview shows the pick hint" 4 "use --pick" a send text --to "$NAME_B" --message "e2e ambiguous $TOK"
t "--pick 1 resolves it (the newest chat) and really sends through the daemon" 0 "Sent \(sync daemon\)" a send text --to "$NAME_B" --pick 1 --message "e2e picked $TOK" --confirm
t "chats show with --pick 2 reaches the older chat" 0 "ID:  +99999999" a chats show "$NAME_B" --pick 2
sqlite3 "$(dba)" "DELETE FROM chats WHERE id='99999999'"
# exit 6, right after a send (the daemon is still inside its 5-15 s pacing gap): the client gives up first, the send may still happen
t "a delegated send that outlives --timeout exits 6 (unconfirmed)" 6 "may or may not have happened" a send text --to "$NAME_B" --message "e2e timeout $TOK" --timeout 3s --confirm
tw "B received the picked message" "e2e picked $TOK" b messages list --chat "$NAME_A" --limit 10
tw "...and the daemon really sent the timed-out one afterwards (so 6 was the honest answer)" "e2e timeout $TOK" b messages list --chat "$NAME_A" --limit 12

# guards
t "--read-only refuses a confirmed send" 5 "read-only" a --read-only send text --to "$NAME_B" --message "never sent" --confirm
t "unknown recipient" 4 "no chat has" a send text --to "Nobody Here" --message x --confirm
t "unknown flag is a usage error (2)" 2 "unknown flag" a chats list --nope
t "history restore says not available" 7 "not available" a history restore


# ---- video and audio over the encrypted chat -------------------------------------------------------------
if command -v ffmpeg >/dev/null; then
  CLIP=e2e-clip-$TOK.mp4; M4A=e2e-voice-$TOK.m4a; OGG=e2e-voice-$TOK.ogg
  ffmpeg -loglevel error -y -f lavfi -i testsrc=duration=3:size=320x240:rate=15 -f lavfi -i sine=frequency=440:duration=3 -c:v libx264 -pix_fmt yuv420p -c:a aac -shortest "$DIR/rel/$CLIP"
  ffmpeg -loglevel error -y -f lavfi -i sine=frequency=330:duration=3 -c:a aac -b:a 48k "$DIR/rel/$M4A"
  ffmpeg -loglevel error -y -f lavfi -i sine=frequency=330:duration=3 -c:a libopus -b:a 24k "$DIR/rel/$OGG"
  t "send a video (auto kind), caption, through the daemon" 0 "Sent \(sync daemon\)" bash -c "cd '$DIR/rel' && '$BIN' --account a send file --to '$NAME_B' --file '$CLIP' --caption 'e2e video $TOK' --confirm"
  t "send an m4a (auto kind) through the daemon" 0 "Sent \(sync daemon\)" bash -c "cd '$DIR/rel' && '$BIN' --account a send file --to '$NAME_B' --file '$M4A' --confirm"
  t "send an ogg (auto kind) through the daemon" 0 "Sent \(sync daemon\)" bash -c "cd '$DIR/rel' && '$BIN' --account a send file --to '$NAME_B' --file '$OGG' --confirm"
  tw "B lists the three files" '"kind": "audio"' b --json messages list --chat "$NAME_A" --limit 4
  J=$(b --json messages list --chat "$NAME_A" --limit 4)
  VID=$(jq -r '[.data[]|select(.kind=="video")][0].id' <<<"$J"); AUD=$(jq -r '[.data[]|select(.kind=="audio")][0].id' <<<"$J"); AUD2=$(jq -r '[.data[]|select(.kind=="audio")][1].id' <<<"$J")
  chk "video is a video, m4a and ogg are audio (not documents)" "kinds $(jq -c '[.data[]|.kind]' <<<"$J")" bash -c "[ '$VID' != null ] && [ '$AUD2' != null ]"
  t "B downloads the video" 0 "Saved [0-9]+ bytes" b media download "$VID" --output "$DIR/dl/vid.mp4"
  chk "video bytes identical" "cmp equal" cmp -s "$DIR/rel/$CLIP" "$DIR/dl/vid.mp4"
  t "B downloads the first audio" 0 "Saved [0-9]+ bytes" b media download "$AUD" --output "$DIR/dl/aud1.bin"
  t "B downloads the second audio" 0 "Saved [0-9]+ bytes" b media download "$AUD2" --output "$DIR/dl/aud2.bin"
  chk "audio bytes identical (m4a and ogg, in either order)" "cmp equal" bash -c "{ cmp -s '$DIR/rel/$M4A' '$DIR/dl/aud1.bin' && cmp -s '$DIR/rel/$OGG' '$DIR/dl/aud2.bin'; } || { cmp -s '$DIR/rel/$OGG' '$DIR/dl/aud1.bin' && cmp -s '$DIR/rel/$M4A' '$DIR/dl/aud2.bin'; }"
else
  skip "video and audio" "ffmpeg not on PATH"
fi

# ---- a plain (not encrypted) group of three accounts -----------------------------------------------------
if [ -n "$NAME_C" ] && [ -n "$COOKIES_C" ] && [ -n "$GROUP" ]; then
  t "auth login C (cookie file)" 0 "Logged in as" c auth login --cookie-file "$COOKIES_C"
  start_daemon c
  t "A lists the group as kind group, with its name" 0 "$GROUP +group" a chats list
  t "B lists the group as kind group" 0 "$GROUP +group" b chats list
  t "C lists the group as kind group" 0 "$GROUP +group" c chats list
  t "group text A->group through the daemon" 0 "Sent \(sync daemon\)" a send text --to "$GROUP" --message "e2e group a $TOK" --confirm
  tw "B reads A's group text live" "e2e group a $TOK" b messages list --chat "$GROUP" --limit 6
  tw "C reads A's group text live" "e2e group a $TOK" c messages list --chat "$GROUP" --limit 6
  t "group text B->group" 0 "Sent \(sync daemon\)" b send text --to "$GROUP" --message "e2e group b $TOK" --confirm
  t "group text C->group" 0 "Sent \(sync daemon\)" c send text --to "$GROUP" --message "e2e group c $TOK" --confirm
  tw "A reads C's group text" "e2e group c $TOK" a messages list --chat "$GROUP" --limit 8
  chk "A reads B's group text too" "row present" bash -c "'$BIN' --account a messages list --chat '$GROUP' --limit 8 | grep -aq 'e2e group b $TOK'"
  GA=$(waitid a "$GROUP" "e2e group a $TOK"); GB=$(waitid a "$GROUP" "e2e group b $TOK")
  t "B reacts to A's group text" 0 "Sent \(sync daemon\)" b send react "$GA" "👍" --to "$GROUP" --confirm
  tw "A sees B's reaction" "e2e group a $TOK +👍" a messages list --chat "$GROUP" --limit 8
  tw "C sees it too" "e2e group a $TOK +👍" c messages list --chat "$GROUP" --limit 8
  t "C reacts to B's group text" 0 "Sent \(sync daemon\)" c send react "$GB" "🔥" --to "$GROUP" --confirm
  tw "A sees C's reaction" "e2e group b $TOK +🔥" a messages list --chat "$GROUP" --limit 8
  t "C takes the reaction back (empty emoji)" 0 "Sent \(sync daemon\)" c send react "$GB" "" --to "$GROUP" --confirm
  for _ in $(seq 15); do a messages list --chat "$GROUP" --limit 8 | grep -a "e2e group b $TOK" | grep -q "🔥" || break; sleep 3; done
  chk "A no longer sees the taken-back reaction" "line without the emoji" bash -c "! '$BIN' --account a messages list --chat '$GROUP' --limit 8 | grep -a 'e2e group b $TOK' | grep -q '🔥'"
  t "--reply-to in a plain chat is refused, not faked" 1 "not supported for non-encrypted" a send text --to "$GROUP" --message "e2e never" --reply-to "$GB" --confirm
  t "a file to a plain chat goes through Mercury upload (v0.1.4)" 0 "Sent \(sync daemon\)" a send file --to "$GROUP" --file "$DIR/rel/$DOC" --caption "e2e plain file $TOK" --confirm
  tw "B lists the plain-group file" "e2e plain file $TOK" b messages list --chat "$GROUP" --limit 8
  PD=$(waitid b "$GROUP" "e2e plain file $TOK")
  t "B downloads the plain-group file" 0 "Saved [0-9]+ bytes" b media download "$PD" --output "$DIR/dl/plain-doc"
  chk "plain-group file bytes identical" "cmp equal" cmp -s "$DIR/rel/$DOC" "$DIR/dl/plain-doc"
  t "a second plain send through the same daemon still works (one LightSpeed connection for good)" 0 "Sent \(sync daemon\)" a send text --to "$GROUP" --message "e2e group a2 $TOK" --confirm
  kill "$DPID_C" 2>/dev/null; wait "$DPID_C" 2>/dev/null; DPID_C=
else
  skip "plain group (3 accounts)" "set NAME_C, COOKIES_C and GROUP"
fi

# ---- an END-TO-END ENCRYPTED group, created by msgr itself (Messenger's web client only makes plain groups) -----------
EG="e2ee grp $TOK"; IDB=$(b --json auth status | jq -r .data.user_id)
EGM=(--member "$IDB"); [ -n "$NAME_C" ] && [ -n "$COOKIES_C" ] && { start_daemon c; EGM+=(--member "$(c --json auth status | jq -r .data.user_id)"); }
t "group create without --confirm is a preview" 0 "Nothing was created" a group create --name "$EG" "${EGM[@]}"
t "group create with a name over 25 characters is refused" 2 "1 to 25" a group create --name "$EG $EG" "${EGM[@]}" --confirm
t "group create with an unknown member name is refused" 4 "no chat has" a group create --name "$EG" --member "Nobody Here" --confirm
t "group create --confirm through the daemon" 0 "Created group" a group create --name "$EG" "${EGM[@]}" --confirm
EGID=$(a --json chats list | jq -r --arg n "$EG" '[.data[]|select(.name==$n)][0].id // empty')
t "the creator lists it as an encrypted group" 0 "$EG +group +e2ee" a chats list
tw "the other member is told about it (name and kind) without a message" "$EG +group +e2ee" b chats list
t "encrypted group text A->group" 0 "Sent \(sync daemon\)" a send text --to "$EG" --message "e2ee group a $TOK" --confirm
tw "B reads A's encrypted group text" "e2ee group a $TOK" b messages list --chat "$EG" --limit 6
t "encrypted group text B->group" 0 "Sent \(sync daemon\)" b send text --to "$EG" --message "e2ee group b $TOK" --confirm
tw "A reads B's encrypted group text" "e2ee group b $TOK" a messages list --chat "$EG" --limit 6
EA=$(waitid b "$EG" "e2ee group a $TOK"); EB=$(waitid a "$EG" "e2ee group b $TOK")
t "B reacts to A's encrypted group text" 0 "Sent \(sync daemon\)" b send react "$EA" "👍" --to "$EG" --confirm
tw "A sees B's reaction in the encrypted group" "e2ee group a $TOK +👍" a messages list --chat "$EG" --limit 8
t "A reacts to B's encrypted group text" 0 "Sent \(sync daemon\)" a send react "$EB" "🔥" --to "$EG" --confirm
tw "B sees A's reaction in the encrypted group" "e2ee group b $TOK +🔥" b messages list --chat "$EG" --limit 8
t "B takes its reaction back" 0 "Sent \(sync daemon\)" b send react "$EA" "" --to "$EG" --confirm
for _ in $(seq 15); do a messages list --chat "$EG" --limit 8 | grep -a "e2ee group a $TOK" | grep -q "👍" || break; sleep 3; done
chk "A no longer sees the taken-back reaction in the encrypted group" "line without the emoji" bash -c "! '$BIN' --account a messages list --chat '$EG' --limit 8 | grep -a 'e2ee group a $TOK' | grep -q '👍'"
t "--reply-to inside an encrypted group" 0 "Sent \(sync daemon\)" b send text --to "$EG" --message "e2ee group reply $TOK" --reply-to "$EA" --confirm
ER=$(waitid a "$EG" "e2ee group reply $TOK")
chk "A sees the quote in the encrypted group" "reply_to=$(a --json messages show "$ER" | jq -r .data.reply_to) want $EA" [ "$(a --json messages show "$ER" | jq -r .data.reply_to)" = "$EA" ]
t "a file to the encrypted group" 0 "Sent \(sync daemon\)" bash -c "cd '$DIR/rel' && '$BIN' --account a send file --to '$EG' --file './$DOC' --confirm"
tw "B lists the document in the encrypted group" "\[document\]" b messages list --chat "$EG" --limit 8
EDOC=$(b --json messages list --chat "$EG" --limit 8 | jq -r '[.data[]|select(.kind=="document")][0].id')
t "B downloads the group document" 0 "Saved [0-9]+ bytes" b media download "$EDOC" --output "$DIR/dl/egroup-doc"
chk "group document bytes identical" "cmp equal" cmp -s "$DIR/rel/$DOC" "$DIR/dl/egroup-doc"
if [ ${#EGM[@]} = 4 ]; then
  tw "C reads the encrypted group text too" "e2ee group a $TOK" c messages list --chat "$EG" --limit 12
  t "C answers in the encrypted group" 0 "Sent \(sync daemon\)" c send text --to "$EG" --message "e2ee group c $TOK" --confirm
  tw "A reads C's answer" "e2ee group c $TOK" a messages list --chat "$EG" --limit 12
  kill "$DPID_C" 2>/dev/null; wait "$DPID_C" 2>/dev/null; DPID_C=
fi

# ---- chat management (0.2.0): edit, unsend, groups (encrypted and plain), mute, block, lookup, timer, delete --------------------
t "edit preview" 0 "Nothing was changed" a send edit "$EA" --to "$EG" --message "x"
t "edit of the other member's message is refused" 2 "not yours" a send edit "$EB" --to "$EG" --message "x" --confirm
EM=$(a --json send text --to "$EG" --message "e2e mgmt $TOK" --confirm | jq -r .data.id)
tw "B reads the message to be edited" "e2e mgmt $TOK" b messages list --chat "$EG" --limit 6
t "A edits it in the encrypted group" 0 "Edited" a send edit "$EM" --to "$EG" --message "e2e mgmt edited $TOK" --confirm
tw "B reads the edited text" "e2e mgmt edited $TOK" b messages list --chat "$EG" --limit 6
t "A unsends it" 0 "Unsent" a send unsend "$EM" --to "$EG" --confirm
for _ in $(seq 15); do b messages list --chat "$EG" --limit 8 | grep -aq "e2e mgmt edited $TOK" || break; sleep 3; done
chk "B no longer has the unsent message" "absent" bash -c "! '$BIN' --account b messages list --chat '$EG' --limit 8 | grep -aq 'e2e mgmt edited $TOK'"
t "remove for me is refused in an encrypted chat" 7 "encrypted" a send remove "$EA" --to "$EG"
t "mute is refused in an encrypted chat" 7 "not supported" a chats mute "$EG"
t "group info (live read of the encrypted group)" 0 "$EG" a group info "$EG"
t "group rename" 0 "Renamed" a group rename "$EG" --name "$EG r" --confirm
tw "B reads the new name from Meta" "$EG r" b group info "$EGID"
t "group admin B" 0 "Admin changed" a group admin "$EG r" --member "$IDB" --confirm
tw "A's group info flags B as admin" "$IDB.*admin" a group info "$EG r"
t "group admin revoke" 0 "Admin changed" a group admin "$EG r" --member "$IDB" --revoke --confirm
t "A leaves the encrypted group" 0 "Left" a group leave "$EG r" --confirm
t "A deletes the chat" 0 "Deleted" a chats delete "$EG r" --confirm
chk "the deleted chat is gone from the list" "absent" bash -c "! '$BIN' --account a chats list | grep -aq '$EG'"
PG="plain grp $TOK"
t "plain group create" 0 "Created group" a group create --plain --name "$PG" --member "$IDB" --confirm
tw "B sees the plain group" "$PG +group" b chats list
t "mute the plain group for 2h" 0 "Muted" a chats mute "$PG" --for 2h --confirm
t "chats show says muted" 0 "Muted:" a chats show "$PG"
t "unmute the plain group" 0 "Unmuted" a chats unmute "$PG" --confirm
PM=$(a --json send text --to "$PG" --message "plain mgmt $TOK" --confirm | jq -r .data.id)
tw "B reads the plain group text" "plain mgmt $TOK" b messages list --chat "$PG" --limit 6
t "edit in the plain group" 0 "Edited" a send edit "$PM" --to "$PG" --message "plain mgmt edited $TOK" --confirm
tw "B reads the edit" "plain mgmt edited $TOK" b messages list --chat "$PG" --limit 6
t "unsend in the plain group" 0 "Unsent" a send unsend "$PM" --to "$PG" --confirm
PR=$(a --json send text --to "$PG" --message "plain rm $TOK" --confirm | jq -r .data.id)
t "remove for me in the plain group" 0 "Removed" a send remove "$PR" --to "$PG" --confirm
t "plain group rename" 0 "Renamed" a group rename "$PG" --name "$PG r" --confirm
tw "B reads the plain group's new name" "$PG r +group" b chats list
t "A leaves the plain group" 0 "Left" a group leave "$PG r" --confirm
t "A deletes the plain group chat" 0 "Deleted" a chats delete "$PG r" --confirm
t "contacts lookup finds B" 0 "$NAME_B" a contacts lookup "${NAME_B%% *}"
t "block B" 0 "Blocked" a contacts block "$NAME_B" --confirm
tw "lookup flags B as blocked" '"blocked": true' a --json contacts lookup "${NAME_B%% *}"
t "unblock B" 0 "Unblocked" a contacts unblock "$NAME_B" --confirm
t "share a location" 0 "Location sent" a send location --to "$NAME_B" --lat 48.8584 --lng 2.2945 --name "e2e place $TOK" --confirm
tw "B stores the point" "e2e place $TOK" b messages list --chat "$NAME_A" --limit 6
t "disappearing timer on" 0 "Timer set" a chats disappear "$NAME_B" --after 24h --confirm
t "disappearing timer off" 0 "Timer set" a chats disappear "$NAME_B" --after off --confirm

# forced cooldown: sends are refused, and the daemon closes both sockets and exits 5 by itself
UNTIL=$(( ($(date +%s)+7200)*1000 ))
sqlite3 "$(dba)" "INSERT INTO app_state VALUES('cooldown_reason','e2e forced cooldown'),('cooldown_until_ms','$UNTIL') ON CONFLICT(key) DO UPDATE SET value=excluded.value"
t "cooldown shows the forced reason" 0 "e2e forced cooldown" a cooldown
t "a confirmed send is refused during the cooldown" 5 "cooldown until" a send text --to "$NAME_B" --message "e2e never $TOK" --confirm
t "...and says why in --json" 5 '"reason": "cooldown"' a --json send text --to "$NAME_B" --message "e2e never $TOK" --confirm
t "auth status --check is refused during the cooldown" 5 "cooldown until" a auth status --check
t "auth logout --remote is refused during the cooldown (no silent local fallback)" 5 "cooldown until" a auth logout --remote
for _ in $(seq 50); do kill -0 "$DPID_A" 2>/dev/null || break; sleep 3; done
wait "$DPID_A"; DRC=$?; DPID_A=
chk "the daemon exited by itself with code 5 after the cooldown started" "exit $DRC" [ "$DRC" = 5 ]
chk "...and said why" "$(grep -a 'cooldown is active' "$DIR/follow-a.log" | tail -1 | cut -c1-90)" grep -aq "cooldown is active" "$DIR/follow-a.log"
t "doctor: the daemon is gone and the cooldown is listed" 1 "FAIL +cooldown" a doctor
t "cooldown --clear" 0 "No cooldown" a cooldown --clear
kill "$DPID_B" 2>/dev/null; wait "$DPID_B" 2>/dev/null; DPID_B=


# ---- fault injection: no packet reaches Meta (needs passwordless sudo; E2E_FAULT=1) ------------------------
if [ "${E2E_FAULT:-}" = 1 ] && sudo -n true 2>/dev/null; then
  UNIT=msgr-e2e-fault-$TOK; FL=$DIR/fault-b.log; : >"$FL"
  # B's own store; its daemon is stopped above. The cgroup path must exist when the rule is added, so the daemon starts first.
  ( systemd-run --user --scope --unit="$UNIT" -- "$BIN" --account b --debug sync --follow >"$FL" 2>&1; echo "EXIT=$?" >>"$FL" ) &
  for _ in $(seq 60); do grep -aq "connected as" "$FL" && break; sleep 1; done
  CG=$(systemctl --user show -p ControlGroup --value "$UNIT.scope" | sed 's#^/##'); LV=$(awk -F/ '{print NF}' <<<"$CG")
  sudo -n nft add table inet msgre2e && sudo -n nft add chain inet msgre2e out '{ type filter hook output priority 0; policy accept; }' && sudo -n nft add rule inet msgre2e out socket cgroupv2 level "$LV" \"$CG\" counter reject
  for _ in $(seq 60); do grep -aq '^EXIT=' "$FL" && break; sleep 3; done
  sudo -n nft delete table inet msgre2e
  chk "network cut: the daemon gives up after 5 failed reconnects and exits 1" "$(grep -a '^EXIT=' "$FL")" grep -aq '^EXIT=1$' "$FL"
  DROPS=$(sed 's/\x1b\[[0-9;]*m//g' "$FL" | grep -ac 'WRN LightSpeed socket dropped')
  chk "...after logging the failed reconnects (the 5th failure is the give-up)" "$DROPS warnings" bash -c "[ $DROPS -ge 3 ] && [ $DROPS -le 5 ]"
  t "a lost network is not a ban: no cooldown was started" 0 "No cooldown" b cooldown

  # 429: a network namespace whose www.facebook.com is a local TLS server answering 429 to everything (SSL_CERT_FILE carries its certificate)
  FD=$DIR/f429; mkdir -p "$FD/home"; rm -rf "$DIR/fault-store"; cp -r "$MSGR_STORE_DIR/accounts/b" "$DIR/fault-store"; rm -f "$DIR/fault-store/LOCK" "$DIR/fault-store/delegate.sock"
  openssl req -x509 -newkey rsa:2048 -nodes -keyout "$FD/key.pem" -out "$FD/cert.pem" -days 2 -subj "/CN=www.facebook.com" -addext "subjectAltName=DNS:www.facebook.com" 2>/dev/null
  printf '127.0.0.1 localhost www.facebook.com facebook.com\n' >"$FD/hosts"
  cat >"$FD/srv.py" <<SRVEOF
import http.server, ssl
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        print("GET", self.path, flush=True); self.send_response(429); self.send_header("Content-Length", "0"); self.end_headers()
    do_POST = do_GET
    def log_message(self, *a): pass
s = http.server.ThreadingHTTPServer(("127.0.0.1", 443), H)
c = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER); c.load_cert_chain("$FD/cert.pem", "$FD/key.pem")
s.socket = c.wrap_socket(s.socket, server_side=True); s.serve_forever()
SRVEOF
  NS=msgre2e$$
  sudo -n ip netns add "$NS" && sudo -n mkdir -p /etc/netns/"$NS" && sudo -n cp "$FD/hosts" /etc/netns/"$NS"/hosts && sudo -n ip netns exec "$NS" ip link set lo up
  sudo -n ip netns exec "$NS" python3 "$FD/srv.py" >"$FD/srv.log" 2>&1 &
  sleep 2
  inns() { sudo -n ip netns exec "$NS" sudo -n -u "$USER" env SSL_CERT_FILE="$FD/cert.pem" HOME="$FD/home" "$BIN" --store "$DIR/fault-store" "$@"; }
  t "HTTP 429 on the Messenger page: exit 5, 12 h cooldown started" 5 "cooldown 12 h started" inns auth status --check
  t "cooldown shows the 429" 0 "Reason: .*429" inns cooldown
  UNTIL_TS=$(inns --json cooldown | jq -r .data.until); LEFT=$(( $(date -d "$UNTIL_TS" +%s) - $(date +%s) ))
  chk "...and ends about 12 h from now" "$LEFT s left" bash -c "[ $LEFT -gt 39600 ] && [ $LEFT -lt 46800 ]"
  t "a confirmed send is refused during the cooldown" 5 "cooldown until" inns send text --to "$NAME_A" --message "e2e never $TOK" --confirm
  t "...with reason cooldown in --json" 5 '"reason": "cooldown"' inns --json send text --to "$NAME_A" --message "e2e never $TOK" --confirm
  t "sync is refused during the cooldown" 5 "cooldown until" inns sync --once --idle-exit 3s
  GETS=$(grep -ac '^GET' "$FD/srv.log")
  chk "Meta saw exactly one request (no retry storm on 429)" "$GETS GET" [ "$GETS" = 1 ]
  sudo -n kill $(sudo -n ip netns pids "$NS") 2>/dev/null; sleep 1; sudo -n ip netns delete "$NS"; sudo -n rm -f /etc/netns/"$NS"/hosts; sudo -n rmdir /etc/netns/"$NS" 2>/dev/null; sudo -n rmdir /etc/netns 2>/dev/null
  rm -rf "$DIR/fault-store"
else
  skip "fault injection (network cut, HTTP 429)" "set E2E_FAULT=1 and have passwordless sudo"
fi

# ---- local logout keeps the encrypted-chat device; login again reuses it ---------------------------------
t "auth logout A (local)" 0 "Logged out locally" a auth logout
t "auth status A after logout" 3 "not logged in" a auth status
chk "device.db is kept by the local logout" "device.db present" test -f "$MSGR_STORE_DIR/accounts/a/device.db"
t "auth login A again reuses the same device number" 0 "device #$DEV_A" a auth login --cookie-file "$COOKIES_A"
t "auth status --check A after the re-login" 0 "Facebook accepts the session: yes" a auth status --check
t "A can still decrypt and send after the re-login (same device)" 0 "Sent \(" a send text --to "$NAME_B" --message "e2e after relogin $TOK" --confirm
t "B reads it" 0 "e2e after relogin $TOK" bash -c "'$BIN' --account b sync --once --idle-exit 8s >/dev/null 2>&1; '$BIN' --account b messages list --chat '$NAME_A' --limit 6"

# ---- remote logout (ends the browser session of B too) ----------------------------------------------------
if [ "${E2E_REMOTE_LOGOUT:-1}" = 1 ]; then
  t "auth logout B --remote (removes the device at Meta; may end the web session)" 0 "Logged out and removed" b auth logout --remote
  t "auth status B after logout" 3 "not logged in" b auth status
  chk "remote logout deleted device.db" "device.db gone" test ! -f "$MSGR_STORE_DIR/accounts/b/device.db"
else
  skip "auth logout B --remote" "E2E_REMOTE_LOGOUT=0 (it registers a new device at Meta on the next run and ends B's web session)"
  t "auth logout B (local)" 0 "Logged out locally" b auth logout
fi
t "auth logout A (local, final)" 0 "Logged out locally" a auth logout
finish
