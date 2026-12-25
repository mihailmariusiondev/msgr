package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func open(t *testing.T) *DB {
	t.Helper()
	d, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func TestChatsMessagesSearch(t *testing.T) {
	d := open(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(d.UpsertContact(Contact{ID: "111", Name: "Ana Lopez"}))
	must(d.UpsertContact(Contact{ID: "222", Name: "Ana Pop"}))
	must(d.UpsertChat(Chat{ID: "111", JID: "111@msgr", E2EE: true}))
	must(d.UpsertChat(Chat{ID: "222"}))
	must(d.UpsertMessage(Message{ChatID: "111", ID: "m1", SenderID: "111", TS: 1000, Body: "hello wonderful world"}))
	must(d.UpsertMessage(Message{ChatID: "111", ID: "m2", SenderID: "me", TS: 2000, FromMe: true, Body: "reply here"}))
	must(d.UpsertMessage(Message{ChatID: "111", ID: "m3", SenderID: "111", TS: 3000, Body: "third (one) \"quoted\" - dash"}))
	must(d.UpsertMessage(Message{ChatID: "222", ID: "m4", SenderID: "222", TS: 500, Body: "other chat world"}))

	hits, err := d.SearchMessages("wonderful", MessageFilter{})
	must(err)
	if len(hits) != 1 || hits[0].ID != "m1" {
		t.Fatalf("fts hits = %+v", hits)
	}
	if hits, _ = d.SearchMessages(`(one) "quoted" -`, MessageFilter{}); len(hits) != 1 {
		t.Fatalf("punctuation must not break the query, got %d hits", len(hits))
	}
	if hits, _ = d.SearchMessages("world", MessageFilter{Chat: "222"}); len(hits) != 1 || hits[0].ID != "m4" {
		t.Fatalf("chat filter: %+v", hits)
	}
	must(d.UpdateBody("111", "m1", "edited text"))
	if hits, _ = d.SearchMessages("wonderful", MessageFilter{}); len(hits) != 0 {
		t.Fatal("fts must follow edits")
	}
	must(d.DeleteMessage("111", "m1"))
	if hits, _ = d.SearchMessages("edited", MessageFilter{}); len(hits) != 0 {
		t.Fatal("fts must follow deletes")
	}

	ms, err := d.ListMessages(MessageFilter{Chat: "111", Asc: true})
	must(err)
	if len(ms) != 2 || ms[0].ID != "m2" || ms[1].ID != "m3" {
		t.Fatalf("list = %+v", ms)
	}
	if ms, _ = d.ListMessages(MessageFilter{Chat: "111", FromMe: true}); len(ms) != 1 || ms[0].ID != "m2" {
		t.Fatalf("from-me = %+v", ms)
	}
	if ms, _ = d.ListMessages(MessageFilter{After: 2500}); len(ms) != 1 || ms[0].ID != "m3" {
		t.Fatalf("after = %+v", ms)
	}

	// unread counts what others wrote after my last message (m3 only), and only for chat 111.
	un, err := d.ListChats("", true, false, 0)
	must(err)
	if len(un) != 2 || un[0].ID != "111" || un[0].Unread != 1 {
		t.Fatalf("unread chats = %+v", un)
	}
	if un[0].Name != "Ana Lopez" {
		t.Fatalf("a DM takes its contact name, got %q", un[0].Name)
	}
}

func TestResolveChat(t *testing.T) {
	d := open(t)
	_ = d.UpsertContact(Contact{ID: "111", Name: "Ana Lopez"})
	_ = d.UpsertContact(Contact{ID: "222", Name: "Ana Pop"})
	_ = d.UpsertContact(Contact{ID: "333", Name: "Bob"})
	for _, id := range []string{"111", "222", "333"} {
		_ = d.UpsertChat(Chat{ID: id, JID: id + "@msgr", LastTS: int64(len(id))})
	}
	if c, _, err := d.ResolveChat("111", 0, false); err != nil || c.ID != "111" {
		t.Fatalf("by id: %v %+v", err, c)
	}
	if c, _, err := d.ResolveChat("111@msgr", 0, false); err != nil || c.ID != "111" {
		t.Fatalf("by jid: %v %+v", err, c)
	}
	if c, _, err := d.ResolveChat("bob", 0, false); err != nil || c.ID != "333" {
		t.Fatalf("by exact name: %v %+v", err, c)
	}
	if c, _, err := d.ResolveChat("pop", 0, false); err != nil || c.ID != "222" {
		t.Fatalf("by fragment: %v %+v", err, c)
	}
	if _, many, err := d.ResolveChat("ana", 0, false); !errors.Is(err, ErrAmbiguous) || len(many) != 2 {
		t.Fatalf("ambiguous: %v %v", err, many)
	}
	if c, _, err := d.ResolveChat("ana", 2, false); err != nil || c.ID == "" {
		t.Fatalf("pick: %v %+v", err, c)
	}
	if _, _, err := d.ResolveChat("nobody", 0, false); err == nil {
		t.Fatal("unknown name must fail")
	}
	if _, _, err := d.ResolveChat("100%", 0, false); err == nil {
		t.Fatal("LIKE wildcards must be escaped")
	}
	// Sends resolve exactly: a fragment or an empty name never picks the recipient.
	if _, _, err := d.ResolveChat("pop", 0, true); err == nil {
		t.Fatal("exact mode must refuse a name fragment")
	}
	if c, _, err := d.ResolveChat("ana pop", 0, true); err != nil || c.ID != "222" {
		t.Fatalf("exact mode, full name: %v %+v", err, c)
	}
	if c, _, err := d.ResolveChat("111", 0, true); err != nil || c.ID != "111" {
		t.Fatalf("exact mode, id: %v %+v", err, c)
	}
	for _, exact := range []bool{false, true} {
		if _, _, err := d.ResolveChat("  ", 0, exact); err == nil {
			t.Fatalf("an empty name must match nothing (exact=%v)", exact)
		}
	}
}

func TestUpsertChatKeepsKind(t *testing.T) {
	d := open(t)
	_ = d.UpsertChat(Chat{ID: "g1", Kind: "group", E2EE: true})
	_ = d.UpsertMessage(Message{ChatID: "g1", ID: "m1", TS: 5, Body: "hi"}) // bumps the chat with Kind == ""
	_ = d.UpsertChat(Chat{ID: "g1"})
	if c, _, err := d.ResolveChat("g1", 0, true); err != nil || c.Kind != "group" {
		t.Fatalf("a message must not turn a group into a dm: %+v %v", c, err)
	}
	_ = d.UpsertMessage(Message{ChatID: "new", ID: "m1", TS: 1, Body: "x"})
	if c, _, _ := d.ResolveChat("new", 0, true); c.Kind != "dm" {
		t.Fatalf("a new chat defaults to dm, got %q", c.Kind)
	}
	_ = d.UpsertChat(Chat{ID: "g1", Kind: "other"})
	if c, _, _ := d.ResolveChat("g1", 0, true); c.Kind != "other" {
		t.Fatalf("an explicit kind still updates, got %q", c.Kind)
	}
}

func TestSearchBlankAndPerms(t *testing.T) {
	dir := t.TempDir()
	old := syscall.Umask(0o022)
	d, err := Open(dir)
	syscall.Umask(old)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if ms, err := d.SearchMessages("   ", MessageFilter{}); err != nil || len(ms) != 0 {
		t.Fatalf("blank search must be empty, not an FTS error: %v %v", ms, err)
	}
	_ = d.UpsertMessage(Message{ChatID: "1", ID: "m", TS: 1, Body: "x"})
	for _, f := range []string{"messages.db", "messages.db-wal", "messages.db-shm"} {
		if st, err := os.Stat(filepath.Join(dir, f)); err == nil && st.Mode().Perm()&^0o600 != 0 {
			t.Fatalf("%s mode %o under umask 022", f, st.Mode().Perm())
		}
	}
}

// The chat list must not keep showing a text that was edited or unsent.
func TestTheSnippetFollowsEditsAndDeletes(t *testing.T) {
	d := open(t)
	_ = d.UpsertMessage(Message{ChatID: "111", ID: "m1", TS: 1000, Kind: "text", Body: "first"})
	_ = d.UpsertMessage(Message{ChatID: "111", ID: "m2", TS: 2000, Kind: "text", Body: "second"})
	_ = d.UpsertChat(Chat{ID: "111", LastTS: 2001}) // Meta's thread row of an encrypted chat: a later time, no snippet
	for _, step := range []struct {
		do   func() error
		want string
	}{
		{func() error { return d.DeleteMessage("111", "m1") }, "second"},
		{func() error { return d.UpdateBody("111", "m2", "edited") }, "edited"},
		{func() error { return d.UpsertMessage(Message{ChatID: "111", ID: "m3", TS: 3000, Kind: "image"}) }, "[image]"},
		{func() error { return d.DeleteMessage("111", "m3") }, "edited"},
		{func() error { return d.DeleteMessage("111", "m2") }, ""},
	} {
		if err := step.do(); err != nil {
			t.Fatal(err)
		}
		if c, err := d.GetChat("111"); err != nil || c.Snippet != step.want {
			t.Fatalf("snippet %q, want %q (%v)", c.Snippet, step.want, err)
		}
	}
}

func TestReactionsAndState(t *testing.T) {
	d := open(t)
	_ = d.UpsertMessage(Message{ChatID: "1", ID: "m", TS: 1, Body: "x"})
	_ = d.SetReaction("1", "m", "2", "👍", 5)
	_ = d.SetReaction("1", "m", "2", "❤", 6) // same sender replaces
	m, err := d.GetMessage("m", "1")
	if err != nil || m.Reactions != "❤" {
		t.Fatalf("reaction = %q %v", m.Reactions, err)
	}
	_ = d.SetReaction("1", "m", "2", "", 7)
	if m, _ = d.GetMessage("m", ""); m.Reactions != "" {
		t.Fatal("empty emoji removes the reaction")
	}
	_ = d.MapThread(42, "9000")
	if d.ChatForThread(42) != "9000" || d.ChatForThread(7) != "7" {
		t.Fatal("thread mapping")
	}
}

// The echo of a message we sent (same id, new row data) must not turn its kind into the sender id.
func TestUpsertMessageKeepsKind(t *testing.T) {
	d := open(t)
	_ = d.UpsertMessage(Message{ChatID: "c", ID: "m", SenderID: "42", TS: 1, Kind: "text", Body: "hi"})
	_ = d.UpsertMessage(Message{ChatID: "c", ID: "m", SenderID: "42", TS: 2, Body: "hi"})
	if m, _ := d.GetMessage("m", "c"); m.Kind != "text" {
		t.Fatalf("kind after an echo = %q, want text", m.Kind)
	}
	_ = d.UpsertMessage(Message{ChatID: "c", ID: "m", SenderID: "42", TS: 3, Kind: "video"})
	if m, _ := d.GetMessage("m", "c"); m.Kind != "video" {
		t.Fatalf("an explicit kind still updates, got %q", m.Kind)
	}
}

// The request flag is set by SetRequest only (UpsertChat keeps it) and a store from before 0.1.7 gains the column.
func TestRequestFlagAndMigration(t *testing.T) {
	d := open(t)
	if err := d.UpsertChat(Chat{ID: "9", ThreadKey: 5, E2EE: true}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetRequest("9", true); err != nil {
		t.Fatal(err)
	}
	_ = d.UpsertChat(Chat{ID: "9", Name: "later upsert", LastTS: 7})
	if c, _, _ := d.ResolveChat("9", 0, true); !c.Request {
		t.Fatalf("an upsert must not clear the flag: %+v", c)
	}
	_ = d.SetRequest("9", false)
	if c, _, _ := d.ResolveChat("9", 0, true); c.Request {
		t.Fatalf("accepted chat still a request: %+v", c)
	}

	dir := t.TempDir()
	old, err := sql.Open("sqlite3", "file:"+filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`CREATE TABLE chats(id TEXT PRIMARY KEY, jid TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT 'dm', e2ee INTEGER NOT NULL DEFAULT 0,
 thread_key INTEGER NOT NULL DEFAULT 0, name TEXT NOT NULL DEFAULT '', last_ts INTEGER NOT NULL DEFAULT 0, last_read_ts INTEGER NOT NULL DEFAULT 0, snippet TEXT NOT NULL DEFAULT '');
 INSERT INTO chats(id,name) VALUES('1','old chat')`)
	if err != nil {
		t.Fatal(err)
	}
	old.Close()
	nd, err := Open(dir)
	if err != nil {
		t.Fatalf("a pre-0.1.7 store must open: %v", err)
	}
	defer nd.Close()
	if cs, err := nd.ListChats("", false, false, 10); err != nil || len(cs) != 1 || cs[0].Request {
		t.Fatalf("migrated chats: %+v %v", cs, err)
	}
	if err := nd.SetRequest("1", true); err != nil {
		t.Fatal(err)
	}
}

func TestMuteMembersAndDeleteChat(t *testing.T) {
	d := open(t)
	_ = d.UpsertChat(Chat{ID: "g1", Kind: "group", ThreadKey: 5})
	_ = d.UpsertMessage(Message{ChatID: "g1", ID: "m1", Body: "hello", TS: 1})
	_ = d.SetReaction("g1", "m1", "7", "x", 1)
	if err := d.SetMuted("g1", -1); err != nil {
		t.Fatal(err)
	}
	if c, err := d.GetChat("g1"); err != nil || c.MutedUntil != -1 {
		t.Fatalf("muted: %+v %v", c, err)
	}
	_ = d.UpsertChat(Chat{ID: "g1", Name: "later upsert"})
	if c, _ := d.GetChat("g1"); c.MutedUntil != -1 {
		t.Fatalf("an upsert must not clear the mute: %+v", c)
	}
	_ = d.UpsertContact(Contact{ID: "7", Name: "Seven"})
	_ = d.SetMember("g1", "7", true, false)
	_ = d.SetMember("g1", "8", false, false)
	ms, _ := d.Members("g1")
	if len(ms) != 2 || ms[0].ID != "7" || !ms[0].Admin || ms[0].Name != "Seven" {
		t.Fatalf("members (admins first, named): %+v", ms)
	}
	_ = d.SetMember("g1", "8", false, true)
	_ = d.ReplaceMembers("g1", []Member{{ID: "9"}})
	if ms, _ = d.Members("g1"); len(ms) != 1 || ms[0].ID != "9" {
		t.Fatalf("replace: %+v", ms)
	}
	if err := d.DeleteChat("g1"); err != nil {
		t.Fatal(err)
	}
	var n int
	for _, q := range []string{`chats`, `messages`, `reactions`, `members`} {
		_ = d.QueryRow(`SELECT count(*) FROM ` + q).Scan(&n)
		if n != 0 {
			t.Fatalf("%s left %d rows behind", q, n)
		}
	}
	if hits, _ := d.SearchMessages("hello", MessageFilter{}); len(hits) != 0 {
		t.Fatal("the search index kept a deleted chat's message")
	}
}
