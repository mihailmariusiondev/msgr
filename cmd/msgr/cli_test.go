package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mihailmariusiondev/msgr/internal/app"
	"github.com/mihailmariusiondev/msgr/internal/delegate"
	"github.com/mihailmariusiondev/msgr/internal/lock"
	"github.com/mihailmariusiondev/msgr/internal/meta"
	"github.com/mihailmariusiondev/msgr/internal/store"
)

// The CLI tests run the real binary (this test binary re-executed) against a scratch store, with no network.
func TestMain(m *testing.M) {
	if os.Getenv("MSGR_TEST_MAIN") == "1" {
		main()
		return
	}
	// a session opened for real counts its requests in the file every program shares: tests count under a scratch HOME
	home, err := os.MkdirTemp("", "msgr-test-home")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("HOME", home)
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

func msgr(t *testing.T, dir string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"--store", dir}, args...)...)
	cmd.Env = append(os.Environ(), "MSGR_TEST_MAIN=1", "MSGR_READONLY=")
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	}
	return o.String(), e.String(), code
}

func seeded(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.UpsertContact(store.Contact{ID: "20001", Name: "Bob Smith"})
	_ = db.UpsertChat(store.Chat{ID: "20001", JID: "20001@msgr", E2EE: true})
	_ = db.UpsertMessage(store.Message{ChatID: "20001", ID: "m1", SenderID: "20001", TS: 1700000000000, Body: "lunch at noon?"})
	_ = db.UpsertMessage(store.Message{ChatID: "20001", ID: "m2", SenderID: "10001", FromMe: true, TS: 1700000060000, Body: "sure thing"})
	_ = db.UpsertMessage(store.Message{ChatID: "20001", ID: "m3", SenderID: "20001", TS: 1700000120000, Body: "see you there"})
	db.Close()
	return dir
}

func TestReadCommands(t *testing.T) {
	dir := seeded(t)
	out, _, code := msgr(t, dir, "chats", "list")
	if code != 0 || !strings.Contains(out, "Bob Smith") || !strings.Contains(out, "e2ee") {
		t.Fatalf("chats list: %d\n%s", code, out)
	}
	out, _, _ = msgr(t, dir, "--json", "chats", "list", "--unread")
	var env struct{ Data []map[string]any }
	if err := json.Unmarshal([]byte(out), &env); err != nil || len(env.Data) != 1 || env.Data[0]["unread"].(float64) != 1 {
		t.Fatalf("unread json: %v\n%s", err, out)
	}
	out, _, _ = msgr(t, dir, "messages", "search", "lunch")
	if !strings.Contains(out, "lunch at noon?") || strings.Contains(out, "sure thing") {
		t.Fatalf("search:\n%s", out)
	}
	out, _, _ = msgr(t, dir, "messages", "list", "--chat", "bob", "--from-me")
	if !strings.Contains(out, "sure thing") || strings.Contains(out, "lunch") {
		t.Fatalf("list from-me:\n%s", out)
	}
	out, _, code = msgr(t, dir, "messages", "show", "m3")
	if code != 0 || !strings.Contains(out, "see you there") {
		t.Fatalf("show: %d\n%s", code, out)
	}
	if _, _, code = msgr(t, dir, "messages", "show", "nope"); code != 4 {
		t.Fatalf("missing message exit = %d", code)
	}
	if out, _, _ = msgr(t, dir, "contacts", "search", "smith"); !strings.Contains(out, "20001") {
		t.Fatalf("contacts:\n%s", out)
	}
	if out, _, _ = msgr(t, dir, "chats", "show", "Bob"); !strings.Contains(out, "Encrypted: true") || !strings.Contains(out, "sure thing") {
		t.Fatalf("chats show:\n%s", out)
	}
}

func TestSendGatesAndExitCodes(t *testing.T) {
	dir := seeded(t)
	out, _, code := msgr(t, dir, "send", "text", "--to", "Bob Smith", "--message", "hi")
	if code != 0 || !strings.Contains(out, "Nothing was sent") {
		t.Fatalf("without --confirm only a preview is printed: %d\n%s", code, out)
	}
	if _, errs, code := msgr(t, dir, "--read-only", "send", "text", "--to", "Bob Smith", "--message", "hi", "--confirm"); code != 5 || !strings.Contains(errs, "read-only") {
		t.Fatalf("read-only must refuse (5): %d %s", code, errs)
	}
	// --confirm needs the id or the exact name: a fragment or an empty --to must not pick the only chat
	for _, to := range []string{"Bob", "smith", ""} {
		if _, errs, code := msgr(t, dir, "send", "text", "--to", to, "--message", "hi", "--confirm"); code != 4 || !strings.Contains(errs, "exact name") {
			t.Fatalf("--to %q must be refused with 4: %d %s", to, code, errs)
		}
	}
	if _, _, code = msgr(t, dir, "send", "text", "--to", "Nobody", "--message", "hi", "--confirm"); code != 4 {
		t.Fatalf("unknown recipient exit = %d", code)
	}
	// no session in the store: a confirmed send must fail with 3 before touching the network
	if _, errs, code := msgr(t, dir, "send", "text", "--to", "Bob Smith", "--message", "hi", "--confirm"); code != 3 || !strings.Contains(errs, "not logged in") {
		t.Fatalf("no session exit = %d %s", code, errs)
	}
	if _, _, code = msgr(t, dir, "send", "text", "--message", "hi"); code != 2 {
		t.Fatalf("missing --to is a usage error, got %d", code)
	}
	if _, _, code = msgr(t, dir, "nonsense"); code != 2 {
		t.Fatalf("unknown command exit = %d", code)
	}
}

// What a message carries is said before any connection: a card is no file, and a message with two files has no third.
func TestDownloadNamesWhatAMessageHas(t *testing.T) {
	dir := seeded(t)
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.UpsertMessage(store.Message{ChatID: "20001", ID: "card", Kind: "card", MediaJSON: `{"type":"card","name":"A page","url":"https://example.test/p","id":"1"}`})
	_ = db.UpsertMessage(store.Message{ChatID: "20001", ID: "two", Kind: "image", MediaJSON: `{"type":"image","url":"https://example.test/a","id":"1","more":[{"type":"image","url":"https://example.test/b","id":"2"}]}`})
	db.Close()
	for _, c := range []struct{ id, part, says string }{{"card", "1", "https://example.test/p"}, {"two", "3", "it has 2"}, {"m1", "1", "no media"}} {
		if _, errs, code := msgr(t, dir, "media", "download", c.id, "--part", c.part); code != 1 || !strings.Contains(errs, c.says) {
			t.Errorf("%s --part %s: %d %s", c.id, c.part, code, errs)
		}
	}
	if out, _, _ := msgr(t, dir, "messages", "show", "two", "--json"); strings.Count(out, "https://example.test/") != 2 {
		t.Errorf("both files must be listed: %s", out)
	}
}

func TestSmallFixes(t *testing.T) {
	dir := seeded(t)
	if _, errs, code := msgr(t, dir, "--read-only", "media", "download", "m1"); code != 5 || !strings.Contains(errs, "read-only") {
		t.Fatalf("media download must honour --read-only: %d %s", code, errs)
	}
	if _, errs, code := msgr(t, dir, "messages", "search", "   "); code != 0 {
		t.Fatalf("blank search: %d %s", code, errs)
	}
	if _, _, code := msgr(t, dir, "chats", "list", "--nope"); code != 2 {
		t.Fatalf("unknown flag must be usage (2), got %d", code)
	}
	if out, _, code := msgr(t, dir, "--json", "--read-only", "cooldown", "--clear"); code != 5 || !strings.Contains(out, `"reason": "read-only"`) {
		t.Fatalf("exit 5 must say why: %d %s", code, out)
	}
	out, _, _ := msgr(t, dir, "--json", "cooldown")
	if strings.Contains(out, "until") {
		t.Fatalf("an inactive cooldown has no until: %s", out)
	}
	// a runtime error that merely contains a usage-looking word is a failure (1), not a usage error (2)
	for _, in := range []string{"verification required", "bad flag state", "the server accepts nothing"} {
		if exitCode(errors.New(in)) != 1 {
			t.Fatalf("%q must map to 1", in)
		}
	}
	for _, in := range []string{`unknown command "x" for "msgr"`, "accepts 1 arg(s), received 0", `required flag(s) "to" not set`} {
		if exitCode(errors.New(in)) != 2 {
			t.Fatalf("%q must map to 2", in)
		}
	}
}

func TestCooldownBlocksSends(t *testing.T) {
	dir := seeded(t)
	db, _ := store.Open(dir)
	_ = db.SetState("cooldown_reason", "checkpoint required")
	_ = db.SetState("cooldown_until_ms", "99999999999999")
	db.Close()
	if _, errs, code := msgr(t, dir, "send", "text", "--to", "Bob", "--message", "hi", "--confirm"); code != 5 || !strings.Contains(errs, "cooldown") {
		t.Fatalf("cooldown must block sends: %d %s", code, errs)
	}
	if out, _, _ := msgr(t, dir, "cooldown"); !strings.Contains(out, "checkpoint required") {
		t.Fatalf("cooldown status:\n%s", out)
	}
	if out, _, _ := msgr(t, dir, "cooldown", "--clear"); !strings.Contains(out, "No cooldown") {
		t.Fatalf("clear:\n%s", out)
	}
}

func TestAuthAndHistory(t *testing.T) {
	dir := seeded(t)
	if _, _, code := msgr(t, dir, "auth", "status"); code != 3 {
		t.Fatalf("status without session exit = %d", code)
	}
	if _, errs, code := msgr(t, dir, "auth", "login", "--cookies", "c_user=1; xs=2"); code != 2 || !strings.Contains(errs, "datr") {
		t.Fatalf("login with missing cookie: %d %s", code, errs)
	}
	if _, errs, code := msgr(t, dir, "history", "restore"); code != 7 || !strings.Contains(errs, "not available") {
		t.Fatalf("history restore stub: %d %s", code, errs)
	}
	out, _, code := msgr(t, dir, "--json", "doctor")
	if code == 0 || !strings.Contains(out, `"checks"`) { // fails: no session
		t.Fatalf("doctor: %d\n%s", code, out)
	}
}

func TestLoginRejectsBadCookiesWithoutWriting(t *testing.T) {
	dir := t.TempDir()
	for _, in := range []string{"c_user=1; xs=2", `{"c_user":"1"}`, "garbage"} {
		if _, _, code := msgr(t, dir, "auth", "login", "--cookies", in); code != 2 {
			t.Fatalf("%q: exit %d, want 2", in, code)
		}
	}
	if _, err := os.Stat(dir + "/session.json"); err == nil {
		t.Fatal("rejected cookies must not create session.json")
	}
}

// group create: validated and previewed with no network; a confirmed one without a session fails 3 before any request.
func TestGroupCreate(t *testing.T) {
	dir := seeded(t)
	out, _, code := msgr(t, dir, "group", "create", "--name", "Team", "--member", "Bob Smith", "--member", "30003")
	if code != 0 || !strings.Contains(out, "Nothing was created") || !strings.Contains(out, "20001, 30003") {
		t.Fatalf("preview resolves the members to ids: %d\n%s", code, out)
	}
	for name, args := range map[string][]string{
		"no member":     {"--name", "Team"},
		"name too long": {"--name", strings.Repeat("x", 26), "--member", "30003"},
		"empty name":    {"--name", "", "--member", "30003"},
	} {
		if _, _, code = msgr(t, dir, append([]string{"group", "create"}, args...)...); code != 2 {
			t.Fatalf("%s must be a usage error, got %d", name, code)
		}
	}
	if _, _, code = msgr(t, dir, "group", "create", "--name", "Team", "--member", "Nobody"); code != 4 {
		t.Fatalf("an unknown member name must exit 4, got %d", code)
	}
	if _, errs, code := msgr(t, dir, "--read-only", "group", "create", "--name", "Team", "--member", "30003", "--confirm"); code != 5 || !strings.Contains(errs, "read-only") {
		t.Fatalf("read-only must refuse (5): %d %s", code, errs)
	}
	if _, errs, code := msgr(t, dir, "group", "create", "--name", "Team", "--member", "30003", "--confirm"); code != 3 || !strings.Contains(errs, "not logged in") {
		t.Fatalf("no session exit = %d %s", code, errs)
	}
}

// Marketplace chats: listing title next to the chat, mark-read previewed and gated like every write.
func TestMarketplaceChatAndMarkRead(t *testing.T) {
	dir := seeded(t)
	db, _ := store.Open(dir)
	_ = db.UpsertChat(store.Chat{ID: "2411", Kind: "marketplace", ThreadKey: 2411, Name: "Buyer · Flat, 3 rooms", LastTS: 5})
	db.Close()
	out, _, code := msgr(t, dir, "chats", "show", "2411")
	if code != 0 || !strings.Contains(out, "Kind:      marketplace") || !strings.Contains(out, "Listing:   Flat, 3 rooms") {
		t.Fatalf("chats show: %d\n%s", code, out)
	}
	out, _, _ = msgr(t, dir, "--json", "chats", "list")
	if !strings.Contains(out, `"listing_title": "Flat, 3 rooms"`) {
		t.Fatalf("json listing_title missing:\n%s", out)
	}
	if out, _, code = msgr(t, dir, "send", "read", "--to", "2411"); code != 0 || !strings.Contains(out, "Nothing was sent") {
		t.Fatalf("send read previews: %d\n%s", code, out)
	}
	if _, errs, code := msgr(t, dir, "--read-only", "send", "read", "--to", "2411", "--confirm"); code != 5 || !strings.Contains(errs, "read-only") {
		t.Fatalf("read-only must refuse: %d %s", code, errs)
	}
	if _, errs, code := msgr(t, dir, "send", "read", "--to", "2411", "--confirm"); code != 3 || !strings.Contains(errs, "not logged in") {
		t.Fatalf("no session: %d %s", code, errs)
	}
}

// Message requests: marked in the list, accept previewed and gated like every write, group create warns about strangers.
func TestMessageRequestsAndGroupWarning(t *testing.T) {
	dir := seeded(t)
	db, _ := store.Open(dir)
	_ = db.UpsertChat(store.Chat{ID: "2918", JID: "2918@g.us", Kind: "group", E2EE: true, ThreadKey: 1692, Name: "real grp", LastTS: 9})
	_ = db.SetRequest("2918", true)
	db.Close()
	out, _, _ := msgr(t, dir, "chats", "list")
	if !strings.Contains(out, "group request") {
		t.Fatalf("chats list must mark the request:\n%s", out)
	}
	out, _, _ = msgr(t, dir, "--json", "chats", "list")
	if !strings.Contains(out, `"request": true`) || strings.Count(out, `"request"`) != 1 {
		t.Fatalf("json must flag only the request chat:\n%s", out)
	}
	if out, _, code := msgr(t, dir, "chats", "show", "real grp"); code != 0 || !strings.Contains(out, "Request:   yes") {
		t.Fatalf("chats show: %d\n%s", code, out)
	}
	if out, _, code := msgr(t, dir, "chats", "accept", "real grp"); code != 0 || !strings.Contains(out, "Nothing was accepted") {
		t.Fatalf("accept previews: %d\n%s", code, out)
	}
	if _, errs, code := msgr(t, dir, "chats", "accept", "Bob Smith", "--confirm"); code != 2 || !strings.Contains(errs, "not a message request") {
		t.Fatalf("an ordinary chat is refused: %d %s", code, errs)
	}
	if _, errs, code := msgr(t, dir, "chats", "accept", "real", "--confirm"); code != 4 || !strings.Contains(errs, "exact name") {
		t.Fatalf("a fragment is refused like a send: %d %s", code, errs)
	}
	if _, errs, code := msgr(t, dir, "--read-only", "chats", "accept", "real grp", "--confirm"); code != 5 || !strings.Contains(errs, "read-only") {
		t.Fatalf("read-only must refuse: %d %s", code, errs)
	}
	if _, errs, code := msgr(t, dir, "chats", "accept", "real grp", "--confirm"); code != 3 || !strings.Contains(errs, "not logged in") {
		t.Fatalf("no session: %d %s", code, errs)
	}
	// Bob has a stored chat, 30003 does not: only the stranger is named in the warning
	out, _, _ = msgr(t, dir, "group", "create", "--name", "Team", "--member", "Bob Smith", "--member", "30003")
	if !strings.Contains(out, "Warning: No chat with 30003 is stored here") || strings.Contains(out, "No chat with 20001") {
		t.Fatalf("warning must name 30003 only:\n%s", out)
	}
	out, _, _ = msgr(t, dir, "group", "create", "--name", "Team", "--member", "Bob Smith")
	if strings.Contains(out, "Warning") {
		t.Fatalf("no warning when every member has a chat:\n%s", out)
	}
	if out, _, _ = msgr(t, dir, "--json", "group", "create", "--name", "Team", "--member", "30003"); !strings.Contains(out, `"warning"`) {
		t.Fatalf("json preview must carry the warning:\n%s", out)
	}
}

// Chaos matrix: the documented exit code for each stored-state cell, with no network.
func TestStoredStateCells(t *testing.T) {
	send := []string{"send", "text", "--to", "Bob Smith", "--message", "hi", "--confirm"}
	set := func(t *testing.T, dir, key, value string) {
		t.Helper()
		db, err := store.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		_ = db.SetState(key, value)
		db.Close()
	}
	dir := seeded(t)
	set(t, dir, "cooldown_reason", "rate-overlimit")
	set(t, dir, "cooldown_until_ms", "1") // long expired: the next gate (no session) answers, not the cooldown
	if _, errs, code := msgr(t, dir, send...); code != 3 || !strings.Contains(errs, "not logged in") {
		t.Fatalf("expired cooldown: %d %s", code, errs)
	}
	set(t, dir, "cooldown_until_ms", "soon") // damaged value: still blocked
	if _, errs, code := msgr(t, dir, send...); code != 5 || !strings.Contains(errs, "cooldown") {
		t.Fatalf("damaged cooldown must block: %d %s", code, errs)
	}
	// Nobody knows when a block that cannot be read ends: it holds, and no command invents a date.
	if _, errs, _ := msgr(t, dir, send...); strings.Contains(errs, "until 2") || strings.Contains(errs, "until 9") {
		t.Fatalf("an unreadable cooldown has no end date: %s", errs)
	}
	for _, args := range [][]string{{"--json", "cooldown"}, {"cooldown"}, {"doctor"}} {
		out, _, _ := msgr(t, dir, args...)
		if strings.Contains(out, `"until"`) || strings.Contains(out, "until 2") || strings.Contains(out, "until 9") || !strings.Contains(out, "unreadable cooldown value") {
			t.Fatalf("%v of an unreadable cooldown: %s", args, out)
		}
	}
	if _, _, code := msgr(t, dir, "cooldown", "--clear"); code != 0 {
		t.Fatalf("clear must work on a damaged value: %d", code)
	}
	for _, garbage := range []string{"", "{not json", "[]", `{"cookies": 5}`} {
		if err := os.WriteFile(dir+"/session.json", []byte(garbage), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, errs, code := msgr(t, dir, send...); code != 3 && code != 1 || strings.Contains(errs, "panic") {
			t.Fatalf("damaged session %q: exit %d %s", garbage, code, errs)
		}
		if _, _, code := msgr(t, dir, "auth", "status"); code == 0 {
			t.Fatalf("damaged session %q must not report logged in", garbage)
		}
	}
}

type envOut struct {
	SchemaVersion int            `json:"schema_version"`
	OK            bool           `json:"ok"`
	Outcome       string         `json:"outcome"`
	ExitCode      int            `json:"exit_code"`
	Data          any            `json:"data"`
	Error         map[string]any `json:"error"`
}

func envOf(t *testing.T, out string) (envOut, map[string]any) {
	t.Helper()
	var e envOut
	var raw map[string]any
	if err := json.Unmarshal([]byte(out), &e); err != nil || json.Unmarshal([]byte(out), &raw) != nil {
		t.Fatalf("stdout is not one JSON envelope: %v\n%s", err, out)
	}
	return e, raw
}

// Every outcome under --json is the family envelope on stdout, and its exit_code is the process exit code.
func TestEnvelope(t *testing.T) {
	dir := seeded(t)
	for _, c := range []struct {
		args    []string
		code    int
		outcome string
		errCode string
	}{
		{[]string{"--json", "nonsense"}, 2, "usage", "usage"}, // cobra fails before it reads any flag
		{[]string{"nonsense", "--json"}, 2, "usage", "usage"},
		{[]string{"--json", "chats", "list", "--nope"}, 2, "usage", "usage"},   // flag parse error
		{[]string{"--json", "messages", "list", "20001"}, 2, "usage", "usage"}, // the chat is a flag, not a positional
		{[]string{"--json", "auth", "status"}, 3, "auth", "auth"},              // not logged in
		{[]string{"--json", "messages", "show", "nope"}, 4, "not_found", "not_found"},
		{[]string{"--json", "--read-only", "cooldown", "--clear"}, 5, "blocked", "blocked"},
		{[]string{"--json", "history", "restore"}, 7, "not_built", "local"},
		{[]string{"--json", "send", "text", "--to", "Bob Smith", "--message", "hi"}, 0, "preview", ""},
		{[]string{"--json", "chats", "list"}, 0, "ok", ""},
		{[]string{"--json", "cooldown", "--clear"}, 0, "ok", ""},
	} {
		out, errs, code := msgr(t, dir, c.args...)
		e, raw := envOf(t, out)
		keys := make([]string, 0, len(raw))
		for k := range raw {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		wantKeys := "data,error,exit_code,ok,outcome,schema_version"
		if _, list := e.Data.([]any); list {
			wantKeys = "data,error,exit_code,next_cursor,ok,outcome,schema_version,truncated"
		}
		if code != c.code || e.ExitCode != c.code || e.Outcome != c.outcome || e.OK != (c.code == 0) || e.SchemaVersion != 2 || strings.Join(keys, ",") != wantKeys {
			t.Fatalf("%v: rc=%d envelope=%+v keys=%v\n%s", c.args, code, e, keys, out)
		}
		if c.code == 0 && (e.Error != nil || errs != "") {
			t.Fatalf("%v: a success carries no error: %v %q", c.args, e.Error, errs)
		}
		if c.code != 0 {
			for _, k := range []string{"code", "message", "retryable", "write_happened", "next_step"} {
				if _, ok := e.Error[k]; !ok || errs != "" {
					t.Fatalf("%v: error.%s missing or stderr used: %q\n%s", c.args, k, errs, out)
				}
			}
			if e.Error["code"] != c.errCode || e.Error["next_step"] == "" {
				t.Fatalf("%v: error code/next_step: %v", c.args, e.Error)
			}
		}
	}
	// without --json a failure stays text on stderr and nothing goes to stdout
	if out, errs, code := msgr(t, dir, "nonsense"); code != 2 || out != "" || !strings.HasPrefix(errs, "error:") {
		t.Fatalf("plain usage error: %d %q %q", code, out, errs)
	}
	// --help is not a command run: no envelope
	if out, _, code := msgr(t, dir, "--json", "chats", "--help"); code != 0 || strings.Contains(out, "schema_version") {
		t.Fatalf("help must stay text: %d\n%s", code, out)
	}
	// what a failing command could still report travels in data
	out, _, _ := msgr(t, dir, "--json", "auth", "status")
	if e, _ := envOf(t, out); e.Data == nil || e.Data.(map[string]any)["logged_in"] != false {
		t.Fatalf("auth status failure keeps its data: %s", out)
	}
}

// Exit 6 (sent, not acknowledged) says the write is unknown (null), never false; busy is the one retryable block.
func TestFailureMapping(t *testing.T) {
	e := failure(app.Exit(app.ExitUnconfirmed, "no ack"), app.ExitUnconfirmed, "")
	if e.Error.Code != "upstream" || e.Outcome != "unconfirmed" || e.Error.WriteHappened != "unknown" || e.Error.Retryable {
		t.Fatalf("exit 6: %+v", e.Error)
	}
	busy := failure(&app.ExitError{Code: app.ExitBlocked, Err: errors.New("busy"), Reason: "busy"}, app.ExitBlocked, "")
	cool := failure(&app.ExitError{Code: app.ExitBlocked, Err: errors.New("c"), Reason: "cooldown"}, app.ExitBlocked, "")
	if !busy.Error.Retryable || busy.Error.Code != "blocked" || cool.Error.Retryable || cool.Error.Code != "cooling_down" {
		t.Fatalf("exit 5 reasons: %+v %+v", busy.Error, cool.Error)
	}
}

// Offline doctor changes nothing in the store: not the session, not LOCK, not messages.db, and it never creates a store.
func TestDoctorWritesNothing(t *testing.T) {
	snap := func(dir string) string {
		var b strings.Builder
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				st, _ := d.Info()
				fmt.Fprintf(&b, "%s %d %d\n", p, st.Size(), st.ModTime().UnixNano())
			}
			return nil
		})
		return b.String()
	}
	dir := seeded(t)
	for _, f := range []string{"session.json", "LOCK"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(`{"user_id":1,"name":"T","cookies":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, f := range []string{"session.json", "LOCK", "messages.db"} {
		_ = os.Chtimes(filepath.Join(dir, f), old, old)
	}
	before := snap(dir)
	for _, args := range [][]string{{"doctor"}, {"--json", "doctor"}} {
		msgr(t, dir, args...)
	}
	if after := snap(dir); after != before {
		t.Fatalf("doctor changed the store:\n--- before\n%s--- after\n%s", before, after)
	}
	fresh := filepath.Join(t.TempDir(), "nostore")
	out, _, code := msgr(t, fresh, "--json", "doctor")
	if _, err := os.Stat(fresh); err == nil || code != 3 { // no store, no session: exit 3 like every doctor without a login
		t.Fatalf("doctor on a missing store must report it, not create it: rc=%d\n%s", code, out)
	}
	e, _ := envOf(t, out)
	d, _ := e.Data.(map[string]any)
	if e.OK || d["checks"] == nil || d["exit_codes"] == nil || d["next_command"] == "" {
		t.Fatalf("doctor failure envelope: %s", out)
	}
	// --live is the documented flag, --connect its hidden old name; both parse (a store with no session skips the connect)
	for _, flag := range []string{"--live", "--connect"} {
		if out, _, code := msgr(t, seeded(t), "--json", "doctor", flag); code == 2 {
			t.Fatalf("doctor %s must parse: %s", flag, out)
		}
	}
}

// Without a daemon the live reads open their own session, and --timeout must end that too: here another process keeps the store lock.
func TestTimeoutEndsALiveReadOnItsOwnConnection(t *testing.T) {
	dir := seeded(t)
	db, _ := store.Open(dir)
	_ = db.UpsertChat(store.Chat{ID: "70001", Kind: "group", Name: "Team", ThreadKey: 70001})
	db.Close()
	l, err := lock.Acquire(context.Background(), dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	for _, args := range [][]string{{"contacts", "lookup", "bob"}, {"group", "info", "Team"}} {
		start := time.Now()
		_, errs, code := msgr(t, dir, append([]string{"--timeout", "300ms", "--lock-wait", "6s"}, args...)...)
		if took := time.Since(start); code == 0 || took > 5*time.Second {
			t.Fatalf("%v: exit %d after %v: %s", args, code, took, errs)
		}
	}
}

// A typo gets the corrected command, a chat given as a positional gets the flag; the offline black-box check relies on both.
func TestUsageHints(t *testing.T) {
	dir := seeded(t)
	for _, c := range []struct {
		args      []string
		bad, want string
	}{
		{[]string{"--json", "doctr"}, "doctr", "doctor"},
		{[]string{"--json", "doctor", "--liev"}, "--liev", "doctor --live"},
		{[]string{"--json", "chats", "lst"}, "lst", "chats list"},
		{[]string{"--json", "messages", "list", "20001"}, "20001", "messages list --chat 20001"},
	} {
		out, _, code := msgr(t, dir, c.args...)
		e, _ := envOf(t, out)
		step, _ := e.Error["next_step"].(string)
		msg, _ := e.Error["message"].(string)
		if code != 2 || !strings.Contains(msg, c.bad) || !strings.Contains(step, c.want) {
			t.Fatalf("%v: rc=%d message=%q next_step=%q", c.args, code, msg, step)
		}
	}
}

// Chat management (edit, unsend, mute, delete, group members, block): previews, gates and refusals, all offline.
func TestManagementWritesPreviewAndGates(t *testing.T) {
	dir := seeded(t)
	db, _ := store.Open(dir)
	_ = db.UpsertChat(store.Chat{ID: "70001", Kind: "group", Name: "Team", ThreadKey: 70001})
	_ = db.UpsertChat(store.Chat{ID: "70002", Kind: "dm", Name: "Plain Pal", ThreadKey: 70002})
	_ = db.UpsertMessage(store.Message{ChatID: "20001", ID: "mine", SenderID: "10001", FromMe: true, Kind: "text", TS: 1700000200000, Body: "old words"})
	_ = db.UpsertMessage(store.Message{ChatID: "70002", ID: "plain-mine", SenderID: "10001", FromMe: true, Kind: "text", TS: 1700000200000, Body: "plain words"})
	_ = db.UpsertMessage(store.Message{ChatID: "70002", ID: "plain-theirs", SenderID: "70002", Kind: "text", TS: 1700000300000, Body: "theirs"})
	db.Close()
	previews := [][]string{
		{"send", "edit", "mine", "--to", "Bob Smith", "--message", "new words"},
		{"send", "unsend", "mine", "--to", "Bob Smith"},
		{"send", "remove", "plain-theirs", "--to", "Plain Pal"},
		{"chats", "mute", "Plain Pal", "--for", "8h"},
		{"chats", "unmute", "Plain Pal"},
		{"chats", "delete", "Plain Pal"},
		{"chats", "disappear", "Bob Smith", "--after", "24h"},
		{"group", "rename", "Team", "--name", "Crew"},
		{"group", "add", "Team", "--member", "30003"},
		{"group", "remove", "Team", "--member", "30003"},
		{"group", "leave", "Team"},
		{"group", "admin", "Team", "--member", "30003", "--revoke"},
		{"contacts", "block", "Bob Smith"},
		{"contacts", "unblock", "30003"},
		{"send", "location", "--to", "Bob Smith", "--lat", "48.8584", "--lng", "2.2945", "--name", "Plaza"},
	}
	for _, args := range previews {
		out, errs, code := msgr(t, dir, args...)
		if code != 0 || !strings.Contains(out, "Preview:") || !strings.Contains(out, "Nothing was changed") {
			t.Fatalf("%v: a write without --confirm only previews (0): %d\n%s%s", args, code, out, errs)
		}
		if _, errs, code = msgr(t, dir, append([]string{"--read-only"}, append(args, "--confirm")...)...); code != 5 || !strings.Contains(errs, "read-only") {
			t.Fatalf("%v: read-only must refuse (5): %d %s", args, code, errs)
		}
		if _, errs, code = msgr(t, dir, append(args, "--confirm")...); code != 3 || !strings.Contains(errs, "not logged in") {
			t.Fatalf("%v: no session must exit 3 before any network use: %d %s", args, code, errs)
		}
	}
	refused := []struct {
		args []string
		code int
		want string
	}{
		{[]string{"send", "edit", "m1", "--to", "Bob Smith", "--message", "x"}, 2, "not yours"},
		{[]string{"send", "unsend", "nope", "--to", "Bob Smith"}, 4, "not found"},
		{[]string{"send", "remove", "mine", "--to", "Bob Smith"}, 7, "encrypted"},
		{[]string{"chats", "mute", "Bob Smith"}, 7, "encrypted"},
		{[]string{"chats", "unmute", "Bob Smith"}, 7, "encrypted"},
		{[]string{"chats", "mute", "Plain Pal", "--for", "5s"}, 2, "at least 1m"},
		{[]string{"chats", "mute", "Plain Pal", "--for", "off"}, 2, "unmute"},
		{[]string{"chats", "mute", "Plain Pal", "--for", "0"}, 2, "unmute"},
		{[]string{"chats", "mute", "Plain Pal", "--for", " OFF "}, 2, "unmute"},
		{[]string{"chats", "disappear", "Team", "--after", "24h"}, 2, "one-to-one"},
		{[]string{"chats", "disappear", "Bob Smith", "--after", "forever"}, 2, "--after off"},
		{[]string{"group", "rename", "Team", "--name", strings.Repeat("x", 26)}, 2, "25 characters"},
		{[]string{"group", "rename", "Plain Pal", "--name", "x"}, 2, "not a group"},
		{[]string{"group", "add", "Team", "--member", "Team"}, 2, "not a person"},
		{[]string{"group", "admin", "Team", "--member", "30003", "--member", "30004"}, 2, "exactly one"},
		{[]string{"contacts", "block", "Team"}, 2, "not a person"},
		{[]string{"send", "location", "--to", "Plain Pal", "--lat", "1", "--lng", "1"}, 2, "encrypted chats only"},
		{[]string{"send", "location", "--to", "Bob Smith", "--lat", "91", "--lng", "1"}, 2, "not a place"},
		{[]string{"group", "add", "Team"}, 2, "member"},
	}
	for _, r := range refused {
		out, errs, code := msgr(t, dir, r.args...)
		if code != r.code || !strings.Contains(out+errs, r.want) {
			t.Fatalf("%v: want exit %d with %q, got %d\n%s%s", r.args, r.code, r.want, code, out, errs)
		}
	}
	for _, off := range []string{"off", "0"} {
		if out, _, _ := msgr(t, dir, "chats", "disappear", "Bob Smith", "--after", off); !strings.Contains(out, "stop disappearing") {
			t.Fatalf("--after %s turns the timer off, the preview must say so:\n%s", off, out)
		}
	}
	out, _, _ := msgr(t, dir, "--json", "group", "create", "--plain", "--name", "Team 2", "--member", "30003")
	if !strings.Contains(out, "plain, not encrypted") || !strings.Contains(out, `"outcome": "preview"`) {
		t.Fatalf("--plain preview:\n%s", out)
	}
}

// Reads are offline: an old (or missing) sync stamp shows as a warning, --requests keeps only requests, and an encrypted chat
// (Meta sends no snippet for those) lists its newest message as the snippet.
func TestStaleStoreWarningRequestsFilterAndSnippet(t *testing.T) {
	dir := seeded(t)
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.UpsertChat(store.Chat{ID: "20002", JID: "20002@msgr", E2EE: true, Name: "Ann Lee"})
	_ = db.SetRequest("20002", true)
	_ = db.UpsertMessage(store.Message{ChatID: "20002", ID: "r1", SenderID: "20002", TS: 1700000200000, Body: "hi there"})
	db.Close()
	setSync := func(ago time.Duration) {
		db, _ := store.Open(dir)
		_ = db.SetState(store.StateLastSync, fmt.Sprint(time.Now().Add(-ago).UnixMilli()))
		db.Close()
	}
	out, errOut, _ := msgr(t, dir, "chats", "list", "--requests")
	if !strings.Contains(out, "Ann Lee") || strings.Contains(out, "Bob Smith") || !strings.Contains(out, "hi there") || errOut != "" {
		t.Fatalf("requests filter / snippet / no stamp (no warning):\nout=%s\nerr=%s", out, errOut)
	}
	setSync(time.Hour)
	_, errOut, _ = msgr(t, dir, "chats", "list")
	if !strings.Contains(errOut, "last synced 1h0m0s ago") || !strings.Contains(errOut, "msgr sync --once") {
		t.Fatalf("stale warning on stderr: %q", errOut)
	}
	out, _, _ = msgr(t, dir, "--json", "messages", "list")
	var env struct{ Warnings []string }
	if err := json.Unmarshal([]byte(out), &env); err != nil || len(env.Warnings) != 1 {
		t.Fatalf("stale warning in the envelope: %v\n%s", err, out)
	}
	setSync(time.Minute)
	if _, errOut, _ = msgr(t, dir, "chats", "list"); errOut != "" {
		t.Fatalf("a fresh store must not warn: %q", errOut)
	}
}

// Every list says beside its data whether --limit cut it: data stays the bare list that scripts read.
func TestListsSayWhenTheyAreCut(t *testing.T) {
	dir := seeded(t)
	db, _ := store.Open(dir)
	_ = db.UpsertContact(store.Contact{ID: "20002", Name: "Ann Smith"})
	if err := db.UpsertChat(store.Chat{ID: "20002", JID: "20002@msgr", LastTS: 1700000000000}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for _, c := range []struct {
		args        []string
		whole, rows int
	}{{[]string{"chats", "list"}, 2, 1}, {[]string{"messages", "list"}, 3, 2}, {[]string{"contacts", "search", "smith"}, 2, 1}} {
		for _, limit := range []int{c.whole, c.rows} {
			out, _, code := msgr(t, dir, append([]string{"--json"}, append(c.args, "--limit", fmt.Sprint(limit))...)...)
			var env map[string]any
			if err := json.Unmarshal([]byte(out), &env); err != nil || code != 0 {
				t.Fatalf("%v: %d %v\n%s", c.args, code, err, out)
			}
			rows, _ := env["data"].([]any)
			cursor, has := env["next_cursor"]
			if len(rows) != limit || env["truncated"] != (limit < c.whole) || !has || cursor != nil {
				t.Fatalf("%v --limit %d: %d rows, truncated %v, next_cursor %v (%v)", c.args, limit, len(rows), env["truncated"], cursor, has)
			}
			text, _, _ := msgr(t, dir, append(c.args, "--limit", fmt.Sprint(limit))...)
			if strings.Contains(text, "TRUNCATED") != (limit < c.whole) {
				t.Fatalf("%v --limit %d in text:\n%s", c.args, limit, text)
			}
		}
	}
	if out, _, _ := msgr(t, dir, "--json", "doctor"); strings.Contains(out, "next_cursor") {
		t.Fatalf("only lists carry the keys:\n%s", out)
	}
}

// A limit of 0 means all, as in chats list; Meta's people search does not say whether it was cut, and msgr must not either.
func TestContactListsSayWhatIsKnown(t *testing.T) {
	dir := seeded(t)
	out, _, _ := msgr(t, dir, "--json", "contacts", "search", "smith", "--limit", "0")
	if _, raw := envOf(t, out); len(raw["data"].([]any)) != 1 || raw["truncated"] != false {
		t.Fatalf("--limit 0 hid a match without saying so:\n%s", out)
	}
	daemon(t, dir, pong(func(context.Context, delegate.Request) (any, int, error) {
		return app.Result{People: []meta.Person{{ID: "20001", Name: "Bob Smith"}}}, 0, nil
	}))
	out, _, _ = msgr(t, dir, "--json", "contacts", "lookup", "bob")
	if _, raw := envOf(t, out); raw["truncated"] != nil || !strings.Contains(out, `"truncated"`) {
		t.Fatalf("lookup:\n%s", out)
	}
}

func TestAnUnclearBlockPointsToTheLookup(t *testing.T) {
	dir := seeded(t)
	daemon(t, dir, pong(func(context.Context, delegate.Request) (any, int, error) {
		return nil, 6, errors.New("no confirmation")
	}))
	for _, verb := range []string{"block", "unblock"} {
		out, _, code := msgr(t, dir, "--json", "contacts", verb, "Bob Smith", "--confirm")
		if e, _ := envOf(t, out); code != 6 || !strings.Contains(e.Error["next_step"].(string), `contacts lookup "Bob Smith"`) || !strings.Contains(e.Error["next_step"].(string), "20001") {
			t.Fatalf("%s: %d\n%s", verb, code, out)
		}
	}
	out, _, _ := msgr(t, dir, hello(dir)[2:]...)
	if e, _ := envOf(t, out); !strings.Contains(e.Error["next_step"].(string), "messages list") {
		t.Fatalf("a message is settled in its chat:\n%s", out)
	}
}

// A panic while the session opens (here: an Env with no store) comes before any request; one after the action started may not.
func TestAPanicBeforeTheSessionIsOpenIsNotSent(t *testing.T) {
	g = globals{}
	defer func() { g = globals{} }()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("no panic: the test proves nothing")
			}
		}()
		_, _, _ = dispatch(context.Background(), &app.Env{Dir: t.TempDir()}, app.Request{Op: "send_text"})
	}()
	if g.wrote {
		t.Fatal("nothing was sent")
	}
}

func TestHintIsOneSlipAway(t *testing.T) {
	for _, c := range []struct {
		a, b string
		near bool
	}{{"--limt", "--limit", true}, {"--limitt", "--limit", true}, {"--lomit", "--limit", true}, {"--liimt", "--limit", true}, {"--unread", "--read", false}, {"--mute", "--unmute", false}} {
		if oneSlip(c.a, c.b) != c.near {
			t.Fatalf("%s -> %s: want %v", c.a, c.b, c.near)
		}
	}
	dir := seeded(t)
	for flag, want := range map[string]string{"--unraed": "Did you mean `msgr --store " + dir + " --json chats list --unread`?", "--uread": "chats list --unread", "--red": "Run `msgr chats list --help`."} {
		if out, _, code := msgr(t, dir, "--json", "chats", "list", flag); code != 2 || !strings.Contains(out, want) {
			t.Fatalf("%s: %d\n%s", flag, code, out)
		}
	}
}

// daemon answers the binary's requests in place of `sync --follow`: no session, no network.
func daemon(t *testing.T, dir string, h delegate.Handler) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go func() { _ = delegate.Serve(ctx, dir, h) }()
	for i := 0; !delegate.Alive(dir); i++ {
		if i > 50 {
			t.Fatal("the fake daemon does not answer")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func pong(h delegate.Handler) delegate.Handler {
	return func(ctx context.Context, r delegate.Request) (any, int, error) {
		if r.Op == "ping" {
			return "pong", 0, nil
		}
		return h(ctx, r)
	}
}

func hello(dir string) []string {
	return []string{"--store", dir, "--json", "send", "text", "--to", "Bob Smith", "--message", "hi", "--confirm"}
}

// The message is out and stdout is a full disk: exit 1 would say it was not sent.
func TestALocalErrorAfterASendIsUnconfirmed(t *testing.T) {
	dir := seeded(t)
	daemon(t, dir, pong(func(context.Context, delegate.Request) (any, int, error) {
		return app.Result{ID: "m9", Chat: "20001"}, 0, nil
	}))
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Skip(err)
	}
	defer full.Close()
	run := func(args []string) int {
		cmd := exec.Command(os.Args[0], args...)
		cmd.Env, cmd.Stdout = append(os.Environ(), "MSGR_TEST_MAIN=1", "MSGR_READONLY="), full
		_ = cmd.Run()
		return cmd.ProcessState.ExitCode()
	}
	if code := run(hello(dir)); code != 6 {
		t.Fatalf("after a send: exit %d, want 6", code)
	}
	if code := run([]string{"--store", dir, "--json", "contacts", "lookup", "bob"}); code != 1 {
		t.Fatalf("after a read: exit %d, want 1", code)
	}
}

// Ctrl+C and SIGTERM end in the envelope: exit 6 when a write is with the daemon, exit 1 for a read.
func TestASignalEndsInTheEnvelope(t *testing.T) {
	for _, c := range []struct {
		args func(string) []string
		code int
		what any
	}{{hello, 6, "unknown"}, {func(dir string) []string { return []string{"--store", dir, "--json", "contacts", "lookup", "bob"} }, 1, false}} {
		for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
			dir, asked := seeded(t), make(chan struct{})
			daemon(t, dir, pong(func(ctx context.Context, _ delegate.Request) (any, int, error) {
				close(asked)
				<-ctx.Done()
				return nil, 1, ctx.Err()
			}))
			cmd := exec.Command(os.Args[0], c.args(dir)...)
			var out bytes.Buffer
			cmd.Env, cmd.Stdout = append(os.Environ(), "MSGR_TEST_MAIN=1", "MSGR_READONLY="), &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			<-asked
			_ = cmd.Process.Signal(sig)
			_ = cmd.Wait()
			e, _ := envOf(t, out.String())
			if cmd.ProcessState.ExitCode() != c.code || e.ExitCode != c.code || e.Error["write_happened"] != c.what {
				t.Fatalf("%v: exit %d\n%s", sig, cmd.ProcessState.ExitCode(), out.String())
			}
		}
	}
}

// A cookie file that was asked for and is empty says so; it never falls back to reading the terminal.
func TestLoginRefusesAnEmptyCookieFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "cookies.txt")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errs, code := msgr(t, dir, "auth", "login", "--cookie-file", file); code != 2 || !strings.Contains(errs, "is empty") {
		t.Fatalf("empty cookie file: %d %s", code, errs)
	}
}

// A completion script and the shell's completions stay as cobra wrote them, --json or not.
func TestCompletionTakesNoEnvelope(t *testing.T) {
	dir := seeded(t)
	for _, args := range [][]string{{"--json", "completion", "bash"}, {"__complete", "--json", "chats", ""}} {
		if out, errs, code := msgr(t, dir, args...); code != 0 || strings.Contains(out, "schema_version") {
			t.Fatalf("%v: %d envelope in the output, or failed: %s", args, code, errs)
		}
	}
}

func TestLocationRefusesNaN(t *testing.T) {
	dir := seeded(t)
	for _, p := range [][2]string{{"NaN", "1"}, {"1", "NaN"}} {
		if out, errs, code := msgr(t, dir, "send", "location", "--to", "Bob Smith", "--lat", p[0], "--lng", p[1]); code != 2 {
			t.Fatalf("%v: exit %d, want 2: %s%s", p, code, out, errs)
		}
	}
}

func TestShowNoMessagesAndPick(t *testing.T) {
	dir := seeded(t)
	if out, errs, code := msgr(t, dir, "chats", "show", "Bob", "--messages", "0"); code != 0 || strings.Contains(out, "see you there") {
		t.Fatalf("--messages 0: %d %s%s", code, out, errs)
	}
	db, _ := store.Open(dir)
	_ = db.UpsertChat(store.Chat{ID: "20009", JID: "20009@msgr", Name: "Bobby", E2EE: true})
	db.Close()
	if _, errs, code := msgr(t, dir, "messages", "show", "m1", "--chat", "bob"); code == 0 || !strings.Contains(errs, "--pick") {
		t.Fatalf("two chats match: %d %s", code, errs)
	}
	var found bool
	for _, n := range []string{"1", "2"} {
		out, _, code := msgr(t, dir, "messages", "show", "m1", "--chat", "bob", "--pick", n)
		found = found || code == 0 && strings.Contains(out, "lunch at noon?")
	}
	if !found {
		t.Fatal("--pick must choose among the chats that match")
	}
}

// The daemon's reason reaches the envelope: a running cooldown is not reported as a new block.
func TestDaemonErrorKeepsItsReason(t *testing.T) {
	dir := t.TempDir()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go delegate.Serve(ctx, dir, func(context.Context, delegate.Request) (any, int, error) {
		return nil, app.ExitBlocked, &app.ExitError{Code: app.ExitBlocked, Err: errors.New("cooldown until later"), Reason: "cooldown"}
	})
	for range 50 {
		if delegate.Alive(dir) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, derr := delegate.Call(ctx, dir, "contacts_lookup", nil, 5*time.Second)
	if env := failure(remoteErr(derr, false), app.ExitBlocked, ""); env.Error.Code != "cooling_down" {
		t.Fatalf("code = %q (%v), want cooling_down", env.Error.Code, derr)
	}
}

// The live pass starts account C only when the plain-group block logged it in, which needs GROUP too.
func TestE2EStartsCOnlyAfterItsLogin(t *testing.T) {
	script, err := os.ReadFile("../../tests/e2e/run.sh")
	if err != nil {
		t.Fatal(err)
	}
	var line string
	for _, l := range strings.Split(string(script), "\n") {
		if strings.HasPrefix(l, "EGM=(") {
			line = l
		}
	}
	for group, want := range map[string]bool{"": false, "g": true} {
		out, err := exec.Command("bash", "-c", `start_daemon() { echo STARTED; }; c() { :; }; jq() { :; }; NAME_C=c COOKIES_C=f IDB=1 GROUP=$1
`+line, "bash", group).Output()
		if got := strings.Contains(string(out), "STARTED"); line == "" || got != want {
			t.Fatalf("GROUP=%q: C started=%v, want %v (%v)", group, got, want, err)
		}
	}
}
