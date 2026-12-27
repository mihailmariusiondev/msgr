package meta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/mihailmariusiondev/msgr/internal/pace"
	"github.com/mihailmariusiondev/msgr/internal/store"
)

func got(s *Session) error {
	select {
	case err := <-s.permanent:
		return err
	default:
		return nil
	}
}

func TestReconnectHookRouting(t *testing.T) {
	s := session(t)
	boom := errors.New("dial failed")
	if !s.mayReconnect(boom, 1) || got(s) != nil {
		t.Fatal("a first failure may retry quietly")
	}
	if s.mayReconnect(boom, maxReconnects) || got(s) == nil {
		t.Fatal("a run of failures must stop the retry loop and be reported")
	}
	if s.mayReconnect(whatsmeow.ErrIQRateOverLimit, 1) || !Blocked(got(s)) {
		t.Fatal("a block must stop retrying and reach Classify as Blocked")
	}
	_ = pace.Set(s.DB, "checkpoint")
	if s.mayReconnect(boom, 1) {
		t.Fatal("no reconnect while a cooldown runs")
	}
}

func TestSocketEventsStartTheStop(t *testing.T) {
	s := session(t)
	for name, evt := range map[string]any{
		"temporary ban":   &events.TemporaryBan{Code: 101},
		"connect failure": &events.ConnectFailure{Reason: 402, Message: "x"},
	} {
		s.onE2EE(evt)
		if err := got(s); err == nil || !Blocked(err) {
			t.Fatalf("%s must be reported as Blocked (12 h cooldown), got %v", name, err)
		}
	}
	for name, evt := range map[string]any{"outdated": &events.ClientOutdated{}, "replaced": &events.StreamReplaced{}, "stream error": &events.StreamError{Code: "515"}} {
		s.onE2EE(evt)
		if err := got(s); err == nil || Blocked(err) {
			t.Fatalf("%s must stop the program without a cooldown, got %v", name, err)
		}
	}
	// LightSpeed: a block or a run of failures stops messagix's endless retry; one blip does not.
	ctx := context.Background()
	s.onLS(ctx, &messagix.TransientDisconnectEvent{Err: errors.New("eof"), ConnectionAttempts: 1})
	if got(s) != nil {
		t.Fatal("one dropped connection is routine")
	}
	s.onLS(ctx, &messagix.TransientDisconnectEvent{Err: errors.New("eof"), ConnectionAttempts: maxReconnects})
	if got(s) == nil {
		t.Fatal("a run of failed reconnects must be reported")
	}
	s.onLS(ctx, &messagix.TransientDisconnectEvent{Err: httpclient.ErrRateLimited, ConnectionAttempts: 1})
	if err := got(s); !Blocked(err) {
		t.Fatalf("a rate limit on the socket must trip the cooldown, got %v", err)
	}
}

func TestReplyParticipant(t *testing.T) {
	s := session(t)
	dm := store.Chat{ID: "2000", E2EE: true, Kind: "dm"}
	grp := store.Chat{ID: "9000", E2EE: true, Kind: "group", JID: "9000@g.us"}
	_ = s.DB.UpsertMessage(store.Message{ChatID: "2000", ID: "theirs", SenderID: "2000", TS: 1})
	_ = s.DB.UpsertMessage(store.Message{ChatID: "2000", ID: "mine", SenderID: "1000", FromMe: true, TS: 2})
	_ = s.DB.UpsertMessage(store.Message{ChatID: "9000", ID: "g1", SenderID: "3000", TS: 3})
	part := func(c store.Chat, id string) string {
		m, err := s.replyMeta(c, id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		return m.GetQuotedMessage().GetParticipant()
	}
	if p := part(dm, "theirs"); p != "2000@msgr" {
		t.Fatalf("quoting their message: %q", p)
	}
	if p := part(dm, "mine"); p != "1000@msgr" {
		t.Fatalf("quoting my own message must name me: %q", p)
	}
	if p := part(grp, "g1"); p != "3000@msgr" {
		t.Fatalf("in a group the participant is the quoted sender, not the group: %q", p)
	}
	if m, err := s.replyMeta(dm, ""); err != nil || m.QuotedMessage != nil {
		t.Fatalf("no reply, no quote: %v %v", m, err)
	}
	if _, err := s.replyMeta(dm, "nope"); err == nil {
		t.Fatal("an unknown quoted message must be refused")
	}
	if _, err := s.replyMeta(store.Chat{ID: "5", E2EE: false}, "theirs"); err == nil {
		t.Fatal("plain chats must refuse --reply-to instead of dropping it silently")
	}
}

func TestStoreFailureIsNotAcknowledged(t *testing.T) {
	s := session(t)
	if !s.handleFB(fb("ok1", false, text("fine"))) {
		t.Fatal("a stored message is acknowledged")
	}
	s.DB.Close()
	if s.handleFB(fb("lost1", false, text("disk full"))) {
		t.Fatal("a message that could not be stored must not be acknowledged (Meta redelivers it)")
	}
}

func TestOnlyTheAuthorEditsOrUnsends(t *testing.T) {
	s := session(t)
	s.handleFB(fb("m1", false, text("original")))
	key := &waCommon.MessageKey{ID: proto.String("m1")}
	edit := &waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_EditMessage{
		EditMessage: &waConsumerApplication.ConsumerApplication_EditMessage{Key: key, Message: &waCommon.MessageText{Text: proto.String("hijacked")}}}}
	other := fb("e1", false, edit)
	other.Info.Sender = waTypes.JID{User: "6666", Server: waTypes.MessengerServer}
	s.handleFB(other)
	if m, _ := s.DB.GetMessage("m1", "2000"); m.Body != "original" {
		t.Fatalf("someone else's edit must be ignored, body = %q", m.Body)
	}
	s.handleFB(fb("e2", false, edit))
	if m, _ := s.DB.GetMessage("m1", "2000"); m.Body != "hijacked" {
		t.Fatalf("the author's edit applies, body = %q", m.Body)
	}
}

func TestGroupKindSurvivesTraffic(t *testing.T) {
	s := session(t)
	evt := fb("g1", false, text("hello group"))
	evt.Info.Chat = waTypes.JID{User: "9000", Server: waTypes.GroupServer}
	s.handleFB(evt)
	s.handleUndecryptable(&events.UndecryptableMessage{Info: evt.Info, DecryptFailMode: events.DecryptFailShow})
	s.lsMessage(9000, "mid.9", 3000, "ls text", 7, "", false)
	if c, _, err := s.DB.ResolveChat("9000", 0, true); err != nil || c.Kind != "group" {
		t.Fatalf("group chat after traffic: %+v %v", c, err)
	}
}

func TestHTTPGetAgentAndCap(t *testing.T) {
	var ua string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua = r.Header.Get("User-Agent")
		_, _ = w.Write([]byte(strings.Repeat("x", 100)))
	}))
	defer srv.Close()
	s := session(t)
	old := maxDownload
	defer func() { maxDownload = old }()
	maxDownload = 1000
	b, err := s.httpGet(context.Background(), srv.URL)
	if err != nil || len(b) != 100 || !strings.Contains(ua, "Mozilla") {
		t.Fatalf("ok download: %d bytes, ua %q, %v", len(b), ua, err)
	}
	maxDownload = 50
	if _, err = s.httpGet(context.Background(), srv.URL); err == nil {
		t.Fatal("a download over the cap must be refused")
	}
}

func cookiesFor(t *testing.T) *Saved {
	t.Helper()
	return &Saved{UserID: 1000, Cookies: map[string]string{"c_user": "1000", "xs": "a", "datr": "d"}, State: []byte(`"not a state"`)}
}

// auth status --check must ask Facebook: with fresh set, the cached state is never consulted.
func TestPrepareFreshSkipsTheCache(t *testing.T) {
	dir := t.TempDir()
	db, _ := store.Open(dir)
	defer db.Close()
	var buf bytes.Buffer
	log := zerolog.New(&buf)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // no network in unit tests: the page load fails at once
	for _, fresh := range []bool{false, true} {
		buf.Reset()
		s, err := newSession(context.Background(), dir, db, log, cookiesFor(t))
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Prepare(ctx, fresh); err == nil {
			t.Fatal("the cancelled context must fail the page load")
		}
		s.Discard()
		if tried := strings.Contains(buf.String(), "cached state unusable"); tried == fresh {
			t.Fatalf("fresh=%v: cached state tried = %v", fresh, tried)
		}
	}
}

// After a reload the old page is dropped; a run that never syncs LightSpeed must not bring it back on Close.
func TestADroppedPageIsNotSavedAgain(t *testing.T) {
	dir := t.TempDir()
	db, _ := store.Open(dir)
	defer db.Close()
	if err := cookiesFor(t).write(dir); err != nil {
		t.Fatal(err)
	}
	s, err := Open(context.Background(), dir, db, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	s.Saved.State = nil
	s.Close()
	if got, err := LoadSaved(dir); err != nil || len(got.State) > 0 {
		t.Fatalf("state=%s err=%v", got.State, err)
	}
}

func TestLocalLogoutKeepsTheDevice(t *testing.T) {
	dir := t.TempDir()
	db, _ := store.Open(dir)
	defer db.Close()
	ctx := context.Background()
	old := syscall.Umask(0o022)
	s, err := newSession(ctx, dir, db, zerolog.Nop(), cookiesFor(t))
	syscall.Umask(old)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(filepath.Join(dir, "device.db")); st.Mode().Perm()&^0o600 != 0 {
		t.Fatalf("device.db holds the Signal keys, mode %o", st.Mode().Perm())
	}
	dev := s.cont.NewDevice()
	dev.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{1}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	dev.ID = &waTypes.JID{User: "1000", Device: 7, Server: waTypes.MessengerServer}
	if err = dev.Save(ctx); err != nil {
		t.Fatal(err)
	}
	s.Saved.State = nil
	if err = s.Saved.write(dir); err != nil {
		t.Fatal(err)
	}
	s.Discard()
	removed, err := Logout(ctx, dir, db, zerolog.Nop(), true)
	if err != nil || removed {
		t.Fatalf("local logout: removed=%v err=%v", removed, err)
	}
	if _, err = os.Stat(filepath.Join(dir, "session.json")); err == nil {
		t.Fatal("session.json must go")
	}
	if _, err = os.Stat(filepath.Join(dir, "device.db")); err != nil {
		t.Fatal("device.db must stay so the next login reuses the device")
	}
	s2, err := newSession(ctx, dir, db, zerolog.Nop(), cookiesFor(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Discard()
	if n, err := storedDevice(ctx, s2.cont, "1000"); n != 7 || err != nil {
		t.Fatalf("login must find the kept device, got #%d %v", n, err)
	}
	if n, err := storedDevice(ctx, s2.cont, "2000"); n != 0 || err != nil {
		t.Fatalf("another account must not inherit it, got #%d %v", n, err)
	}
	_ = s2.cont.Close()
	if _, err = storedDevice(ctx, s2.cont, "1000"); err == nil {
		t.Fatal("an unreadable device.db is no proof that the account has no device: login would register a second one")
	}
}

// A group created while the daemon runs arrives as VerifyThreadExists / ApplyNewGroupThread / SyncUpdateThreadName
// (captured live), never as DeleteThenInsertThread: it must still be a named group, not a nameless dm.
func TestLiveGroupCreationIsAGroup(t *testing.T) {
	s := session(t)
	s.handleTable(&table.LSTable{
		LSVerifyThreadExists:   []*table.LSVerifyThreadExists{{ThreadKey: 1503, ThreadType: table.GROUP_THREAD}},
		LSApplyNewGroupThread:  []*table.LSApplyNewGroupThread{{ThreadKey: 1503, ThreadType: table.GROUP_THREAD, LastActivityTimestampMs: 9}},
		LSInsertMessage:        []*table.LSInsertMessage{{ThreadKey: 1503, MessageId: "mid.g", SenderId: 3000, Text: "hi", TimestampMs: 10}},
		LSSyncUpdateThreadName: []*table.LSSyncUpdateThreadName{{ThreadKey: 1503, ThreadName: "Trace Duo"}},
	})
	c, _, err := s.DB.ResolveChat("Trace Duo", 0, true)
	if err != nil || c.Kind != "group" || c.ID != "1503" || c.E2EE {
		t.Fatalf("live group = %+v %v", c, err)
	}
	s.handleTable(&table.LSTable{LSVerifyThreadExists: []*table.LSVerifyThreadExists{{ThreadKey: 88, ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE}}})
	if _, _, err := s.DB.ResolveChat("88", 0, true); err == nil {
		t.Fatal("an unmapped encrypted thread must not become a chat keyed by its thread key")
	}
}

func TestAudioFilesAreNotDocuments(t *testing.T) {
	ogg := []byte("OggS\x00\x02")
	for path, want := range map[string]string{"voice.m4a": "audio/mp4", "a/b/Voice.OGG": "audio/ogg", "x.opus": "audio/ogg", "note.txt": "text/plain; charset=utf-8"} {
		data := ogg
		if path == "note.txt" {
			data = []byte("hello")
		}
		if got := detectMime(path, data); got != want {
			t.Errorf("detectMime(%q) = %q, want %q", path, got, want)
		}
	}
	if got := detectMime("song.mp3", []byte("ID3\x03\x00\x00\x00\x00\x00\x00")); got != "audio/mpeg" {
		t.Errorf("mp3 = %q", got)
	}
}

// A delegated plain-chat send calls ConnectLS on the daemon's live session: dialling again would rebind the socket to that request.
func TestConnectLSDialsOnce(t *testing.T) {
	s := session(t)
	calls := 0
	s.dialLS = func(context.Context) error { calls++; return nil }
	s.lsReady = make(chan struct{})
	s.lsOnce.Do(func() { close(s.lsReady) })
	for i := 0; i < 3; i++ {
		if err := s.ConnectLS(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("Connect dialled %d times, want 1", calls)
	}
}

// Plain-chat files: documents, videos and audio come as blob attachments, images as plain ones (captured live); both must land on the message.
func TestPlainChatAttachmentsAreStored(t *testing.T) {
	s := session(t)
	s.handleTable(&table.LSTable{
		LSInsertMessage: []*table.LSInsertMessage{
			{ThreadKey: 5, MessageId: "mid.doc", SenderId: 3000, TimestampMs: 1},
			{ThreadKey: 5, MessageId: "mid.img", SenderId: 3000, TimestampMs: 2},
		},
		LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{{ThreadKey: 5, MessageId: "mid.doc", Filename: "a.txt", Filesize: 36, PlayableUrl: "https://cdn.test/a.txt", AttachmentMimeType: "text/plain", TimestampMs: 1}},
		LSInsertAttachment:     []*table.LSInsertAttachment{{ThreadKey: 5, MessageId: "mid.img", PreviewUrl: "https://cdn.test/i.png", AttachmentMimeType: "image/png", TimestampMs: 2}},
	})
	for id, want := range map[string]string{"mid.doc": "document", "mid.img": "image"} {
		m, err := s.DB.GetMessage(id, "5")
		if err != nil || m.Kind != want || !strings.Contains(m.MediaJSON, "https://cdn.test/") || m.SenderID != "3000" {
			t.Errorf("%s = %+v %v, want kind %s with a url", id, m, err, want)
		}
	}
}

// One message can carry several files, and Meta repeats its rows with freshly signed addresses: each file is kept once, with its newest address.
func TestEveryFileOfAMessageIsKept(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(r.URL.RequestURI())) }))
	defer srv.Close()
	s := session(t)
	photos := func(sig string) *table.LSTable {
		return &table.LSTable{
			LSInsertMessage: []*table.LSInsertMessage{{ThreadKey: 5, MessageId: "mid.two", SenderId: 3000, Text: "both", TimestampMs: 1}},
			LSInsertAttachment: []*table.LSInsertAttachment{
				{ThreadKey: 5, MessageId: "mid.two", AttachmentFbid: "1", Filename: "photo.png", PreviewUrl: srv.URL + "/a?" + sig, AttachmentMimeType: "image/png"},
				{ThreadKey: 5, MessageId: "mid.two", Filename: "photo.png", PreviewUrl: srv.URL + "/b?" + sig, AttachmentMimeType: "image/png"},
			},
			LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{{ThreadKey: 5, MessageId: "mid.two", AttachmentFbid: "3", Filename: "a.pdf", PlayableUrl: srv.URL + "/c?" + sig, AttachmentMimeType: "application/pdf"}},
		}
	}
	_ = s.DB.UpsertMessage(store.Message{ChatID: "5", ID: "mid.two", Kind: "image", MediaJSON: `{"type":"image","url":"https://cdn.test/b?old"}`}) // what an older version kept
	s.handleTable(photos("s1"))
	s.handleTable(photos("s2"))
	m, err := s.DB.GetMessage("mid.two", "5")
	if err != nil || m.Kind != "image" || m.Body != "both" {
		t.Fatalf("%+v %v", m, err)
	}
	for i, want := range []struct{ body, name string }{{"/a?s2", "photo.png"}, {"/b?s2", "2-photo.png"}, {"/c?s2", "3-a.pdf"}} {
		data, name, n, err := s.Download(context.Background(), m, i+1)
		if err != nil || string(data) != want.body || name != want.name || n != 3 {
			t.Errorf("file %d: %q %q of %d %v, want %+v", i+1, data, name, n, err, want)
		}
	}
	if _, _, _, err := s.Download(context.Background(), m, 4); err == nil || !strings.Contains(err.Error(), "it has 3") {
		t.Errorf("a fourth file: %v", err)
	}
}

// A shared link or post arrives in a table of its own, sometimes with no message row: its title and address are the message.
func TestSharedCardsAreStored(t *testing.T) {
	s := session(t)
	for range 2 { // Meta repeats rows
		s.handleTable(&table.LSTable{
			LSInsertMessage: []*table.LSInsertMessage{
				{ThreadKey: 5, MessageId: "mid.post", SenderId: 3000, TimestampMs: 2},
				{ThreadKey: 5, MessageId: "mid.text", SenderId: 3000, Text: "look at this", TimestampMs: 3},
			},
			LSInsertXmaAttachment: []*table.LSInsertXmaAttachment{
				{ThreadKey: 5, MessageId: "mid.alone", AttachmentFbid: "11", TitleText: "A page", TimestampMs: 1},
				{ThreadKey: 5, MessageId: "mid.post", TitleText: "A post", ActionUrl: "https://www.example.test/post/1", TimestampMs: 2},
				{ThreadKey: 5, MessageId: "mid.text", AttachmentFbid: "13", TitleText: "A video", TimestampMs: 3},
				{MessageId: "mid.nothread", TitleText: "drifted"},
			},
			LSInsertAttachmentCta: []*table.LSInsertAttachmentCta{
				{AttachmentFbid: "11", ActionUrl: "https://l.example.test/l.php?u=https%3A%2F%2Fexample.test%2Fpage%3Fa%3D1&h=x"},
				{AttachmentFbid: "13", ActionUrl: "https://example.test/video"},
			},
		})
	}
	for id, want := range map[string]struct{ kind, body, name, url string }{
		"mid.alone": {"card", "A page https://example.test/page?a=1", "A page", "https://example.test/page?a=1"},
		"mid.post":  {"card", "A post https://www.example.test/post/1", "A post", "https://www.example.test/post/1"},
		"mid.text":  {"text", "look at this", "A video", "https://example.test/video"},
	} {
		var med Media
		m, err := s.DB.GetMessage(id, "5")
		if err != nil || m.Kind != want.kind || m.Body != want.body || json.Unmarshal([]byte(m.MediaJSON), &med) != nil || med.Type != "card" || med.Name != want.name || med.URL != want.url || med.More != nil {
			t.Errorf("%s = %+v %v, want %+v", id, m, err, want)
		}
		if _, _, err := FileOf(m, 1); err == nil || !strings.Contains(err.Error(), want.url) {
			t.Errorf("%s has no file to download: %v", id, err)
		}
	}
	if _, err := s.DB.GetChat("0"); err == nil {
		t.Error("a row without its thread key made a ghost chat")
	}
}

func TestPlainChatReactionCanBeTakenBack(t *testing.T) {
	s := session(t)
	s.handleTable(&table.LSTable{
		LSInsertMessage:  []*table.LSInsertMessage{{ThreadKey: 5, MessageId: "mid.r", SenderId: 3000, Text: "hi", TimestampMs: 1}},
		LSUpsertReaction: []*table.LSUpsertReaction{{ThreadKey: 5, MessageId: "mid.r", ActorId: 4000, Reaction: "🔥", TimestampMs: 2}},
	})
	count := func() (n int) {
		_ = s.DB.QueryRow(`SELECT count(*) FROM reactions WHERE chat_id='5' AND msg_id='mid.r'`).Scan(&n)
		return n
	}
	if count() != 1 {
		t.Fatal("reaction not stored")
	}
	s.handleTable(&table.LSTable{LSDeleteReaction: []*table.LSDeleteReaction{{ThreadKey: 5, MessageId: "mid.r", ActorId: 4000}}})
	if count() != 0 {
		t.Fatal("reaction still there")
	}
}

// Being added to an encrypted group is the only place its name arrives (captured live): the group must be listed by it.
func TestJoinedGroupStoresNameAndJID(t *testing.T) {
	s := session(t)
	s.onE2EE(&events.JoinedGroup{GroupInfo: waTypes.GroupInfo{JID: waTypes.JID{User: "9100", Server: waTypes.GroupServer}, GroupName: waTypes.GroupName{Name: "Trio"}}})
	c, _, err := s.DB.ResolveChat("Trio", 0, true)
	if err != nil || c.ID != "9100" || c.Kind != "group" || !c.E2EE || c.JID != "9100@g.us" {
		t.Fatalf("joined group: %+v %v", c, err)
	}
}

// A first message from a non-friend has no name; the lookup is a LightSpeed task, so with no open socket it must do nothing
// (and not burn the once-per-process try).
func TestNameLookupNeedsTheLightSpeedSocket(t *testing.T) {
	s := session(t)
	s.nameIfUnknown("7000")
	s.nameIfUnknown("not-an-id")
	if _, tried := s.asked.Load("7000"); tried {
		t.Fatal("no LightSpeed socket: the lookup must not be marked as tried")
	}
	_ = s.DB.UpsertContact(store.Contact{ID: "5", Name: "Known"})
	s.nameIfUnknown("5")
	if _, tried := s.asked.Load("5"); tried {
		t.Fatal("a known contact is not looked up")
	}
}

// A Marketplace chat arrives as thread type 5 (live and on the page) but Meta then reports it as a plain group:
// it must stay "marketplace" (captured live, buyer folder -12, seller folder -2).
func TestMarketplaceThreadKeepsItsKind(t *testing.T) {
	s := session(t)
	s.folderAt.Store(int64(-12), time.Now()) // no real fetch in a test
	s.handleTable(&table.LSTable{
		LSApplyNewGroupThread:  []*table.LSApplyNewGroupThread{{ThreadKey: 2411, ThreadType: table.MARKETPLACE, ParentThreadKey: -12, LastActivityTimestampMs: 9}},
		LSVerifyThreadExists:   []*table.LSVerifyThreadExists{{ThreadKey: 2411, ThreadType: table.GROUP_THREAD, ParentThreadKey: -12}},
		LSSyncUpdateThreadName: []*table.LSSyncUpdateThreadName{{ThreadKey: 2411, ThreadName: "Buyer · Flat, 3 rooms"}},
		LSInsertMessage:        []*table.LSInsertMessage{{ThreadKey: 2411, MessageId: "mid.m", SenderId: 3000, Text: "still available?", TimestampMs: 10}},
	})
	c, _, err := s.DB.ResolveChat("2411", 0, true)
	if err != nil || c.Kind != "marketplace" || c.E2EE || c.Name != "Buyer · Flat, 3 rooms" {
		t.Fatalf("marketplace chat = %+v %v", c, err)
	}
	s.handleTable(&table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{{ThreadKey: 2411, ThreadType: table.MARKETPLACE, ThreadName: "Buyer · Flat, 3 rooms", LastActivityTimestampMs: 11}}})
	if c, _, _ = s.DB.ResolveChat("2411", 0, true); c.Kind != "marketplace" {
		t.Fatalf("the page load changed the kind: %+v", c)
	}
	if ms, _ := s.DB.ListMessages(store.MessageFilter{Chat: "2411", Limit: 5}); len(ms) != 1 || ms[0].Body != "still available?" {
		t.Fatalf("marketplace messages: %+v", ms)
	}
}

// Plain chats take files (Mercury upload) now; encrypted chats cannot be marked read yet.
func TestPlainChatFilesAndMarkRead(t *testing.T) {
	if err := CheckFile(store.Chat{ID: "1", Kind: "marketplace"}, os.Args[0], ""); err != nil {
		t.Fatalf("a file to a plain chat must pass the check: %v", err)
	}
	s := session(t)
	if err := s.MarkRead(context.Background(), store.Chat{ID: "1", E2EE: true}); err == nil || !strings.Contains(err.Error(), "encrypted") {
		t.Fatalf("encrypted mark-read: %v", err)
	}
	if err := s.MarkRead(context.Background(), store.Chat{ID: "2"}); err == nil || !strings.Contains(err.Error(), "unknown LightSpeed thread") {
		t.Fatalf("unmapped thread: %v", err)
	}
}

// An encrypted group made by a stranger sits in the request folder: Meta marks it with LSDeleteThenInsertMessageRequest
// (status 1, keyed by the Facebook thread key), and clears the mark with status 0 once it is accepted (captured live, 12 Dec 2026).
func TestMessageRequestThreadIsFlagged(t *testing.T) {
	s := session(t)
	s.handleTable(&table.LSTable{
		LSVerifyHybridThreadExists:       []*table.LSVerifyHybridThreadExists{{ThreadKey: 1692, ThreadJID: 2918, ThreadType: table.ENCRYPTED_OVER_WA_GROUP}},
		LSUpdateOrInsertThread:           []*table.LSUpdateOrInsertThread{{ThreadKey: 1692, ThreadType: table.ENCRYPTED_OVER_WA_GROUP, ThreadName: "real grp", FolderName: "other"}},
		LSDeleteThenInsertMessageRequest: []*table.LSDeleteThenInsertMessageRequest{{ThreadKey: 1692, MessageRequestStatus: 1}},
	})
	c, _, err := s.DB.ResolveChat("2918", 0, true)
	if err != nil || !c.Request || !c.E2EE || c.ThreadKey != 1692 {
		t.Fatalf("request group = %+v %v", c, err)
	}
	s.handleTable(&table.LSTable{LSDeleteThenInsertMessageRequest: []*table.LSDeleteThenInsertMessageRequest{{ThreadKey: 1692, MessageRequestStatus: 0}}})
	if c, _, _ = s.DB.ResolveChat("2918", 0, true); c.Request {
		t.Fatalf("status 0 must clear the flag: %+v", c)
	}
}

// The request folder is listed in sync group 95 as well (encrypted threads), the Marketplace buyer folder only in group 1.
func TestFolderTasks(t *testing.T) {
	ts := folderTasks(requestFolder, "cur")
	if len(ts) != 2 || ts[0].SyncGroup != 1 || ts[0].Cursor != "cur" || ts[1].SyncGroup != 95 || ts[1].ParentThreadKey != requestFolder || ts[1].Cursor != nil {
		t.Fatalf("request folder tasks: %+v %+v", ts[0], ts[len(ts)-1])
	}
	if ts = folderTasks(-12, "cur"); len(ts) != 1 || ts[0].SyncGroup != 1 {
		t.Fatalf("buyer folder tasks: %+v", ts)
	}
}

// Accepting an encrypted thread uses sync group 95 and its Facebook thread key; a plain one group 1; a chat that is no request is refused.
func TestAcceptTask(t *testing.T) {
	if task, err := acceptTask(store.Chat{ID: "2918", E2EE: true, ThreadKey: 1692, Request: true}); err != nil || task.ThreadKey != 1692 || task.SyncGroup != 95 {
		t.Fatalf("encrypted: %+v %v", task, err)
	}
	if task, err := acceptTask(store.Chat{ID: "1503", ThreadKey: 1503, Request: true}); err != nil || task.ThreadKey != 1503 || task.SyncGroup != 1 {
		t.Fatalf("plain: %+v %v", task, err)
	}
	if _, err := acceptTask(store.Chat{ID: "1", ThreadKey: 1}); err == nil || !strings.Contains(err.Error(), "not a message request") {
		t.Fatalf("not a request: %v", err)
	}
	if _, err := acceptTask(store.Chat{ID: "1", Request: true}); err == nil || !strings.Contains(err.Error(), "unknown LightSpeed thread") {
		t.Fatalf("no thread key: %v", err)
	}
	if err := session(t).AcceptRequest(context.Background(), store.Chat{ID: "1"}); err == nil {
		t.Fatal("AcceptRequest must refuse a chat that is no request before any network use")
	}
}

// Plain chats: another person's unsend arrives as an unsent DeleteThenInsertMessage, an edit as LSEditMessage, a mute as
// LSUpdateThreadMuteSetting and group people as participant rows (all captured live on 15 Dec 2026).
func TestPlainChatManagementEvents(t *testing.T) {
	s := session(t)
	s.handleTable(&table.LSTable{
		LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{{ThreadKey: 5, ThreadType: table.GROUP_THREAD, ThreadName: "Team", MuteExpireTimeMs: -1}},
		LSInsertMessage: []*table.LSInsertMessage{
			{ThreadKey: 5, MessageId: "mid.a", SenderId: 3000, Text: "first", TimestampMs: 1},
			{ThreadKey: 5, MessageId: "mid.b", SenderId: 3000, Text: "second", TimestampMs: 2},
		},
		LSAddParticipantIdToGroupThread: []*table.LSAddParticipantIdToGroupThread{{ThreadKey: 5, ContactId: 3000, IsAdmin: true}, {ThreadKey: 5, ContactId: 4000}},
	})
	if c, _ := s.DB.GetChat("5"); c.MutedUntil != -1 {
		t.Fatalf("the thread row carries the mute: %+v", c)
	}
	s.handleTable(&table.LSTable{
		LSEditMessage:                 []*table.LSEditMessage{{MessageID: "mid.a", Text: "first, edited"}},
		LSDeleteThenInsertMessage:     []*table.LSDeleteThenInsertMessage{{ThreadKey: 5, MessageId: "mid.b", IsUnsent: true}},
		LSUpdateThreadMuteSetting:     []*table.LSUpdateThreadMuteSetting{{ThreadKey: 5, MuteExpireTimeMS: 0}},
		LSRemoveParticipantFromThread: []*table.LSRemoveParticipantFromThread{{ThreadKey: 5, ParticipantId: 4000}},
	})
	if m, err := s.DB.GetMessage("mid.a", "5"); err != nil || m.Body != "first, edited" {
		t.Fatalf("edit: %+v %v", m, err)
	}
	if _, err := s.DB.GetMessage("mid.b", "5"); err == nil {
		t.Fatal("an unsent message must be gone")
	}
	if c, _ := s.DB.GetChat("5"); c.MutedUntil != 0 {
		t.Fatalf("unmute: %+v", c)
	}
	if ms, _ := s.DB.Members("5"); len(ms) != 1 || ms[0].ID != "3000" || !ms[0].Admin {
		t.Fatalf("members: %+v", ms)
	}
}

func TestManagementRefusalsNeedNoSocket(t *testing.T) {
	s := session(t)
	ctx := context.Background()
	enc := store.Chat{ID: "11111", E2EE: true, Kind: "dm"}
	if _, err := s.Edit(ctx, enc, store.Message{ID: "x", Kind: "text"}, "t"); err == nil || !strings.Contains(err.Error(), "your own") {
		t.Fatalf("edit of another's message: %v", err)
	}
	if _, err := s.Edit(ctx, enc, store.Message{ID: "x", Kind: "image", FromMe: true}, "t"); err == nil || !strings.Contains(err.Error(), "text") {
		t.Fatalf("edit of a non-text message: %v", err)
	}
	if _, err := s.Unsend(ctx, enc, store.Message{ID: "x"}); err == nil || !strings.Contains(err.Error(), "your own") {
		t.Fatalf("unsend of another's message: %v", err)
	}
	if err := s.RemoveForMe(ctx, enc, store.Message{ID: "x"}); err == nil || !strings.Contains(err.Error(), "encrypted") {
		t.Fatalf("remove in an encrypted chat: %v", err)
	}
	if err := s.GroupRename(ctx, enc, "x"); err == nil || !strings.Contains(err.Error(), "not a group") {
		t.Fatalf("rename of a DM: %v", err)
	}
	if err := s.GroupMembers(ctx, store.Chat{ID: "1", Kind: "group"}, []string{"abc"}, false); err == nil || !strings.Contains(err.Error(), "not a Facebook id") {
		t.Fatalf("a non-numeric member: %v", err)
	}
	if err := s.SetDisappearing(ctx, store.Chat{ID: "1", Kind: "group", E2EE: true}, time.Hour); err == nil {
		t.Fatal("a timer on a group must be refused")
	}
}

// A changed disappearing-message timer arrives as metadata with no content (captured live): it is stored as a note, not as an unsupported message.
func TestDisappearingTimerNote(t *testing.T) {
	s := session(t)
	evt := fb("eph1", false, nil)
	evt.Message = nil
	evt.FBApplication = &waMsgApplication.MessageApplication{Metadata: &waMsgApplication.MessageApplication_Metadata{
		Ephemeral: &waMsgApplication.MessageApplication_Metadata_ChatEphemeralSetting{ChatEphemeralSetting: &waMsgApplication.MessageApplication_EphemeralSetting{EphemeralExpiration: proto.Uint32(86400)}}}}
	if !s.handleFB(evt) {
		t.Fatal("not stored")
	}
	if m, err := s.DB.GetMessage("eph1", "2000"); err != nil || m.Body != "[disappearing messages: 86400 s]" {
		t.Fatalf("%+v %v", m, err)
	}
	evt.Info.ID = "eph2"
	evt.FBApplication.Metadata.Ephemeral = &waMsgApplication.MessageApplication_Metadata_ChatEphemeralSetting{ChatEphemeralSetting: &waMsgApplication.MessageApplication_EphemeralSetting{EphemeralExpiration: proto.Uint32(0)}}
	s.handleFB(evt)
	if m, _ := s.DB.GetMessage("eph2", "2000"); m.Body != "[disappearing messages: off]" {
		t.Fatalf("%+v", m)
	}
}

func TestLocationMessageIsStoredAsAPoint(t *testing.T) {
	s := session(t)
	lat, lng, name := 48.8584, 2.2945, "Plaza"
	s.handleFB(fb("loc1", false, &waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_LocationMessage{
		LocationMessage: &waConsumerApplication.ConsumerApplication_LocationMessage{Location: &waConsumerApplication.ConsumerApplication_Location{DegreesLatitude: &lat, DegreesLongitude: &lng, Name: &name}}}}))
	if m, err := s.DB.GetMessage("loc1", "2000"); err != nil || m.Kind != "location" || m.Body != "48.8584,2.2945 Plaza" {
		t.Fatalf("%+v %v", m, err)
	}
	if _, err := s.SendLocation(context.Background(), store.Chat{ID: "2000", E2EE: true}, 91, 0, ""); err == nil {
		t.Fatal("latitude 91 must be refused before any socket opens")
	}
}

// An attachment whose transport cannot be read is kept as what it is, with its caption.
func TestUnreadableAttachmentKeepsKindAndCaption(t *testing.T) {
	s := session(t)
	s.handleFB(fb("bad1", false, &waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_ImageMessage{
		ImageMessage: &waConsumerApplication.ConsumerApplication_ImageMessage{Caption: &waCommon.MessageText{Text: proto.String("the receipt")},
			Image: &waCommon.SubProtocol{Payload: []byte{0xff}, Version: proto.Int32(1)}}}}))
	if m, err := s.DB.GetMessage("bad1", ""); err != nil || m.Kind != "image" || m.Body != "the receipt" {
		t.Fatalf("stored = %+v %v", m, err)
	}
}

func TestLocationAndAsRefusals(t *testing.T) {
	s := session(t)
	if _, err := s.SendLocation(context.Background(), store.Chat{ID: "1", E2EE: true}, math.NaN(), 1, ""); err == nil || !strings.Contains(err.Error(), "place on Earth") {
		t.Fatalf("NaN latitude: %v", err)
	}
	if err := CheckFile(store.Chat{ID: "1", Kind: "group"}, os.Args[0], "document"); err == nil {
		t.Fatal("--as cannot be honoured in a plain chat: it must be refused, not ignored")
	}
	if err := CheckFile(store.Chat{ID: "1", Kind: "group"}, os.Args[0], "auto"); err != nil {
		t.Fatalf("auto passes: %v", err)
	}
}

func TestParseCookiesKeepsAPlus(t *testing.T) {
	jar, err := ParseCookies("c_user=1; xs=12%3Aab+c; datr=d")
	if err != nil || jar["xs"] != "12:ab+c" {
		t.Fatalf("xs = %q %v", jar["xs"], err)
	}
}
