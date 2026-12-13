package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/mihailmariusiondev/msgr/internal/store"
)

// The CLI tests run the real binary (this test binary re-executed) against a throwaway store, with no network.
func TestMain(m *testing.M) {
	if os.Getenv("MSGR_TEST_MAIN") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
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
	var chats []map[string]any
	if err := json.Unmarshal([]byte(out), &chats); err != nil || len(chats) != 1 || chats[0]["unread"].(float64) != 1 {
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
	if _, errs, code := msgr(t, dir, "--json", "--read-only", "cooldown", "--clear"); code != 5 || !strings.Contains(errs, `"reason":"read-only"`) {
		t.Fatalf("exit 5 must say why: %d %s", code, errs)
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
