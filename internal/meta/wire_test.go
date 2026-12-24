package meta

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/whatsmeow"
	armadillo "go.mau.fi/whatsmeow/proto"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	"go.mau.fi/whatsmeow/types"

	"github.com/mihailmariusiondev/msgr/internal/store"
)

// plain is a session whose LightSpeed socket is up and answers every task with answer.
func plain(t *testing.T, answer func(socket.Task) (*table.LSTable, error)) *Session {
	s := session(t)
	s.lsReady, s.waReady = make(chan struct{}), make(chan struct{})
	close(s.lsReady)
	s.dialLS = func(context.Context) error { return nil }
	s.exec = func(_ context.Context, ts ...socket.Task) (*table.LSTable, error) { return answer(ts[0]) }
	return s
}

func otid(t socket.Task) string {
	return fmt.Sprint(t.(*socket.SendMessageTask).Otid)
}

// What each answer to a message says about it: only the row that names this message as failed proves that it was not sent.
func TestOnlyAPlainRefusalUnmarksAMessage(t *testing.T) {
	for name, c := range map[string]struct {
		answer func(socket.Task) (*table.LSTable, error)
		wrote  bool
	}{
		"refused": {func(k socket.Task) (*table.LSTable, error) {
			return &table.LSTable{LSMarkOptimisticMessageFailed: []*table.LSMarkOptimisticMessageFailed{{OTID: otid(k), Message: "no"}}}, nil
		}, false},
		"another message failed": {func(socket.Task) (*table.LSTable, error) {
			return &table.LSTable{LSMarkOptimisticMessageFailed: []*table.LSMarkOptimisticMessageFailed{{OTID: "1"}}}, nil
		}, true},
		"error row": {func(socket.Task) (*table.LSTable, error) {
			return &table.LSTable{LSIssueNewError: []*table.LSIssueNewError{{ErrorCode: 1}}}, nil
		}, true},
		"empty":      {func(socket.Task) (*table.LSTable, error) { return &table.LSTable{}, nil }, true},
		"no table":   {func(socket.Task) (*table.LSTable, error) { return nil, nil }, true},
		"lost":       {func(socket.Task) (*table.LSTable, error) { return nil, errors.New("socket closed") }, true},
		"checkpoint": {func(socket.Task) (*table.LSTable, error) { return nil, httpclient.ErrCheckpointRequired }, true},
	} {
		s := plain(t, c.answer)
		_, err := s.sendTask(context.Background(), &socket.SendMessageTask{Otid: 77})
		if err == nil || s.Wrote() != c.wrote || errors.Is(err, ErrUnconfirmed) != c.wrote {
			t.Fatalf("%s: wrote=%v err=%v", name, s.Wrote(), err)
		}
		if name == "checkpoint" && !Blocked(err) {
			t.Fatalf("the block must stay visible, to start the cooldown: %v", err)
		}
	}
}

// The other plain writes: an error row in the answer was reported as done.
func TestAPlainWriteWithAnErrorRowIsUnconfirmed(t *testing.T) {
	bad := &table.LSTable{LSHandleFailedTask: []*table.LSHandleFailedTask{{Message: "temporarily unavailable"}}}
	chat := store.Chat{ID: "5", ThreadKey: 5, Kind: "group", Request: true}
	for name, run := range map[string]func(*Session) error{
		"rename": func(s *Session) error { return s.GroupRename(context.Background(), chat, "x") },
		"read":   func(s *Session) error { return s.MarkRead(context.Background(), chat) },
		"accept": func(s *Session) error { return s.AcceptRequest(context.Background(), chat) },
		"group": func(s *Session) error {
			_, err := s.CreatePlainGroup(context.Background(), "x", []string{"12"})
			return err
		},
		"react": func(s *Session) error {
			_, err := s.reactLS(context.Background(), chat, store.Message{ID: "m"}, "x")
			return err
		},
		"block": func(s *Session) error { return s.Block(context.Background(), "12", false) },
	} {
		s := plain(t, func(socket.Task) (*table.LSTable, error) { return bad, nil })
		if err := run(s); !errors.Is(err, ErrUnconfirmed) || !s.Wrote() {
			t.Fatalf("%s: wrote=%v err=%v", name, s.Wrote(), err)
		}
	}
}

func TestABlockChangeNeedsItsConfirmingRow(t *testing.T) {
	row := func(ok bool) *table.LSTable {
		return &table.LSTable{LSResetUserBlockStatus: []*table.LSResetUserBlockStatus{{ContactID: 12, Success: ok}}}
	}
	for _, c := range []struct {
		answer     *table.LSTable
		err, wrote bool
	}{{row(true), false, true}, {row(false), true, false}, {&table.LSTable{}, true, true}} {
		s := plain(t, func(socket.Task) (*table.LSTable, error) { return c.answer, nil })
		if err := s.Block(context.Background(), "12", false); (err != nil) != c.err || s.Wrote() != c.wrote {
			t.Fatalf("%+v: wrote=%v err=%v", c, s.Wrote(), err)
		}
	}
}

// Encrypted-chat group writes: only a plain 4xx is a refusal, and it does not unmark an earlier step that landed.
func TestIQAnswers(t *testing.T) {
	for code, wrote := range map[int]bool{400: false, 401: false, 404: false, 403: true, 408: true, 429: true, 500: true, 0: true} {
		s := session(t)
		err := s.waErr(fmt.Errorf("group: %w", &whatsmeow.IQError{Code: code}), s.wire())
		if s.Wrote() != wrote || errors.Is(err, ErrUnconfirmed) != wrote {
			t.Fatalf("IQ %d: wrote=%v err=%v", code, s.Wrote(), err)
		}
	}
	s := session(t)
	s.wire()
	if _ = s.waErr(&whatsmeow.IQError{Code: 404}, s.wire()); !s.Wrote() {
		t.Fatal("the first step landed")
	}
	who := func(codes ...int) (res []types.GroupParticipant) {
		for _, c := range codes {
			res = append(res, types.GroupParticipant{Error: c})
		}
		return
	}
	for _, c := range []struct {
		codes      []int
		err, wrote bool
	}{{[]int{0, 0}, false, true}, {[]int{404, 409}, true, false}, {[]int{0, 409}, true, true}, {[]int{403}, true, true}, {nil, true, true}} {
		s := session(t)
		if err := s.participantsErr(who(c.codes...), s.wire()); (err != nil) != c.err || s.Wrote() != c.wrote {
			t.Fatalf("%v: wrote=%v err=%v", c.codes, s.Wrote(), err)
		}
	}
}

// whatsmeow asks who gets an encrypted message before it sends it: an error of that lookup, whatever its code, leaves nothing out.
func TestAFailedLookupBeforeAnEncryptedMessageIsNotSent(t *testing.T) {
	limited := fmt.Errorf("failed to get device list: %w", whatsmeow.ErrIQRateOverLimit)
	for _, c := range []struct {
		err   error
		wrote bool
	}{{limited, false}, {&whatsmeow.IQError{Code: 403}, false}, {&whatsmeow.IQError{Code: 503}, false}, {&whatsmeow.IQError{}, false},
		{whatsmeow.ErrMessageTimedOut, true}, {fmt.Errorf("%w 429", whatsmeow.ErrServerReturnedError), true}, {&whatsmeow.DisconnectedError{Action: "info query"}, true}} {
		s := session(t)
		s.wa = &whatsmeow.Client{}
		s.sendFB = func(context.Context, types.JID, armadillo.RealMessageApplicationSub, *waMsgApplication.MessageApplication_Metadata, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
			return whatsmeow.SendResponse{}, c.err
		}
		chat := store.Chat{ID: "20001", Kind: "dm", E2EE: true}
		for name, write := range map[string]func() error{
			"text":  func() error { _, err := s.SendText(context.Background(), chat, "hi", ""); return err },
			"timer": func() error { return s.SetDisappearing(context.Background(), chat, time.Hour) },
		} {
			s.Begin()
			if err := write(); err == nil || s.Wrote() != c.wrote || errors.Is(err, ErrUnconfirmed) != c.wrote || Blocked(err) != (c.err == limited) {
				t.Fatalf("%s, %v: wrote=%v blocked=%v err=%v", name, c.err, s.Wrote(), Blocked(err), err)
			}
		}
	}
}

// The timer travels as metadata alone: any message beside it, even an empty one, would show up in the chat.
func TestTheDisappearingTimerCarriesNoMessage(t *testing.T) {
	s := session(t)
	s.wa = &whatsmeow.Client{}
	var secs uint32
	s.sendFB = func(_ context.Context, _ types.JID, msg armadillo.RealMessageApplicationSub, md *waMsgApplication.MessageApplication_Metadata, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
		if msg != nil {
			t.Errorf("a message went with the timer: %T", msg)
		}
		secs = md.GetChatEphemeralSetting().GetEphemeralExpiration()
		return whatsmeow.SendResponse{}, nil
	}
	if err := s.SetDisappearing(context.Background(), store.Chat{ID: "20001", Kind: "dm", E2EE: true}, time.Hour); err != nil || secs != 3600 || !s.Wrote() {
		t.Fatalf("secs=%d wrote=%v err=%v", secs, s.Wrote(), err)
	}
}

// A refused unsend used to report success and drop the stored message.
func TestARefusedUnsendKeepsTheMessage(t *testing.T) {
	for _, bad := range []*table.LSTable{{LSHandleFailedTask: []*table.LSHandleFailedTask{{}}}, {LSIssueNewError: []*table.LSIssueNewError{{ErrorCode: 1}}}} {
		s := plain(t, func(socket.Task) (*table.LSTable, error) { return bad, nil })
		mine := store.Message{ChatID: "5", ID: "m", FromMe: true}
		_ = s.DB.UpsertMessage(mine)
		_, err := s.Unsend(context.Background(), store.Chat{ID: "5", ThreadKey: 5}, mine)
		if _, kept := s.DB.GetMessage("m", "5"); !errors.Is(err, ErrUnconfirmed) || kept != nil {
			t.Fatalf("err=%v kept=%v", err, kept)
		}
	}
}

// A local failure after the write (here a closed store) must not hide that it left; the next action on the same session starts clean.
func TestALocalErrorAfterTheWriteKeepsTheMark(t *testing.T) {
	s := plain(t, func(socket.Task) (*table.LSTable, error) { return &table.LSTable{}, nil })
	s.DB.Close()
	if err := s.GroupRename(context.Background(), store.Chat{ID: "5", ThreadKey: 5, Kind: "group"}, "x"); err == nil || !s.Wrote() {
		t.Fatalf("wrote=%v err=%v", s.Wrote(), err)
	}
	s.Begin()
	if s.Wrote() {
		t.Fatal("a new action has written nothing yet")
	}
}
