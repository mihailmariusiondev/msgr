package meta

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/mihailmariusiondev/msgr/internal/store"
)

func TestParseCookies(t *testing.T) {
	want := map[string]string{"c_user": "100", "xs": "a:b:c", "datr": "dd"}
	cases := map[string]string{
		"header":       `c_user=100; xs=a:b:c; datr=dd; ignored=1`,
		"header label": `Cookie: c_user=100; xs=a%3Ab%3Ac; datr=dd`,
		"json object":  `{"c_user":"100","xs":"a:b:c","datr":"dd","extra":"1"}`,
		"json list":    `[{"name":"c_user","value":"100"},{"name":"xs","value":"a:b:c"},{"name":"datr","value":"dd"}]`,
		"curl -H":      `curl 'https://www.facebook.com/messages' -H 'accept: */*' -H 'cookie: c_user=100; xs=a:b:c; datr=dd' --compressed`,
		"curl -b":      `curl 'https://www.facebook.com/' -b "c_user=100; xs=a:b:c; datr=dd"`,
	}
	for name, in := range cases {
		got, err := ParseCookies(in)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s: %s = %q, want %q", name, k, got[k], v)
			}
		}
		if _, ok := got["extra"]; ok || got["ignored"] != "" {
			t.Errorf("%s: unrelated cookies must be dropped: %v", name, got)
		}
	}
	for _, bad := range []string{``, `c_user=1; xs=2`, `{"c_user":"1"}`, `curl https://x.test`} {
		if _, err := ParseCookies(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func session(t *testing.T) *Session {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &Session{DB: db, Saved: &Saved{UserID: 1000}, log: zerolog.Nop(), permanent: make(chan error, 1)}
}

func fb(id string, from bool, content *waConsumerApplication.ConsumerApplication_Content) *events.FBMessage {
	return &events.FBMessage{
		Info: waTypes.MessageInfo{
			MessageSource: waTypes.MessageSource{Chat: waTypes.JID{User: "2000", Server: waTypes.MessengerServer}, Sender: waTypes.JID{User: "2000", Server: waTypes.MessengerServer}, IsFromMe: from},
			ID:            id, Timestamp: time.UnixMilli(1700000000000),
		},
		Message: &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
			Payload: &waConsumerApplication.ConsumerApplication_Payload_Content{Content: content}}},
	}
}

func text(s string) *waConsumerApplication.ConsumerApplication_Content {
	return &waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_MessageText{MessageText: &waCommon.MessageText{Text: &s}}}
}

func TestEncryptedMessageFlow(t *testing.T) {
	s := session(t)
	var seen []string
	s.Notify = func(m store.Message) { seen = append(seen, m.ID) }
	s.handleFB(fb("a1", false, text("hello there")))
	s.handleFB(fb("a2", true, text("mine")))
	key := &waCommon.MessageKey{ID: proto.String("a1")}
	s.handleFB(fb("r1", false, &waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_ReactionMessage{
		ReactionMessage: &waConsumerApplication.ConsumerApplication_ReactionMessage{Key: key, Text: proto.String("👍")}}}))
	s.handleFB(fb("e1", false, &waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_EditMessage{
		EditMessage: &waConsumerApplication.ConsumerApplication_EditMessage{Key: key, Message: &waCommon.MessageText{Text: proto.String("hello edited")}}}}))

	ms, err := s.DB.ListMessages(store.MessageFilter{Chat: "2000", Asc: true})
	if err != nil || len(ms) != 2 {
		t.Fatalf("want 2 stored messages (reaction and edit are not messages), got %d %v", len(ms), err)
	}
	if ms[0].Body != "hello edited" || ms[0].Reactions != "👍" || ms[0].FromMe || ms[0].SenderID != "2000" {
		t.Fatalf("first message = %+v", ms[0])
	}
	if !ms[1].FromMe || ms[1].SenderID != "1000" {
		t.Fatalf("own message must carry my id: %+v", ms[1])
	}
	if strings.Join(seen, ",") != "a1,a2" {
		t.Fatalf("notify = %v", seen)
	}
	c, _, err := s.DB.ResolveChat("2000", 0, false)
	if err != nil || !c.E2EE || c.JID != "2000@msgr" {
		t.Fatalf("chat = %+v %v", c, err)
	}
	s.handleFB(fb("d1", false, &waConsumerApplication.ConsumerApplication_Content{}))
	if m, _ := s.DB.GetMessage("d1", ""); m.Kind != "other" {
		t.Fatalf("unknown content must be stored as other, got %q", m.Kind)
	}
}

func TestLightSpeedTable(t *testing.T) {
	s := session(t)
	s.handleTable(&table.LSTable{
		LSDeleteThenInsertContact:  []*table.LSDeleteThenInsertContact{{Id: 2000, Name: "Bob"}},
		LSVerifyHybridThreadExists: []*table.LSVerifyHybridThreadExists{{ThreadKey: 77, ThreadJID: 2000, ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE}},
		LSDeleteThenInsertThread:   []*table.LSDeleteThenInsertThread{{ThreadKey: 77, ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE, ThreadName: "Bob", LastActivityTimestampMs: 5}},
		LSUpsertMessage:            []*table.LSUpsertMessage{{ThreadKey: 77, MessageId: "mid.1", SenderId: 2000, Text: "legacy text", TimestampMs: 6}},
	})
	c, _, err := s.DB.ResolveChat("Bob", 0, false)
	if err != nil || c.ID != "2000" || !c.E2EE || c.ThreadKey != 77 {
		t.Fatalf("hybrid thread must land on the JID id: %+v %v", c, err)
	}
	if m, err := s.DB.GetMessage("mid.1", "2000"); err != nil || m.Body != "legacy text" || m.Transport != "ls" {
		t.Fatalf("LS message = %+v %v", m, err)
	}
	s.handleTable(&table.LSTable{LSDeleteMessage: []*table.LSDeleteMessage{{ThreadKey: 77, MessageId: "mid.1"}}})
	if _, err := s.DB.GetMessage("mid.1", ""); err == nil {
		t.Fatal("LS delete must remove the message")
	}
}

// Chaos matrix: a drifted table (empty, or rows the decoder left nil or blank) is skipped, never a panic or a stored ghost row.
func TestDriftedLightSpeedTableIsSkippedNotStored(t *testing.T) {
	s := session(t)
	s.handleTable(&table.LSTable{})
	s.handleTable(&table.LSTable{
		LSDeleteThenInsertContact: []*table.LSDeleteThenInsertContact{{}},
		LSDeleteThenInsertThread:  []*table.LSDeleteThenInsertThread{{}},
		LSUpsertMessage:           []*table.LSUpsertMessage{{}},
	})
	if chats, err := s.DB.ListChats("", false, false, 10); err != nil || len(chats) != 0 {
		t.Fatalf("blank rows must not create chats: %v %+v", err, chats)
	}
}

func TestEverConnectedOnlyAfterASocketCameUp(t *testing.T) {
	s := &Session{lsReady: make(chan struct{}), waReady: make(chan struct{})}
	if s.EverConnected() {
		t.Fatal("no socket yet")
	}
	s.lsOnce.Do(func() { close(s.lsReady) })
	if !s.EverConnected() {
		t.Fatal("LightSpeed was up")
	}
}

func TestCaptionOnADocumentIsRefusedBeforeAnySocketOpens(t *testing.T) {
	f := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(f, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := (&Session{}).SendFile(context.Background(), store.Chat{E2EE: true}, f, "cap", "", "", "auto", "")
	if err == nil || !strings.Contains(err.Error(), "images and videos only") {
		t.Fatalf("want the caption refusal, got %v", err)
	}
}
