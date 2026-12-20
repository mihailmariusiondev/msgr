package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/whatsmeow"

	"github.com/mihailmariusiondev/msgr/internal/delegate"
	"github.com/mihailmariusiondev/msgr/internal/meta"
	"github.com/mihailmariusiondev/msgr/internal/pace"
	"github.com/mihailmariusiondev/msgr/internal/store"
)

func env(t *testing.T) *Env {
	t.Helper()
	e, err := Open(t.TempDir(), zerolog.Nop(), false, pace.Range{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.DB.Close() })
	return e
}

func code(err error) int {
	var ee *ExitError
	if errors.As(err, &ee) {
		return ee.Code
	}
	return 0
}

func TestClassify(t *testing.T) {
	e := env(t)
	if got := code(e.Classify(fmt.Errorf("x: %w", whatsmeow.ErrIQRateOverLimit))); got != ExitBlocked {
		t.Fatalf("rate limit = %d", got)
	}
	if until, _ := pace.Active(e.DB); until.IsZero() {
		t.Fatal("a block must start the cooldown")
	}
	if err := e.CheckCooldown(); code(err) != ExitBlocked {
		t.Fatalf("cooldown must block, got %v", err)
	}
	_ = pace.Clear(e.DB)
	if got := code(e.Classify(meta.ErrNoSession)); got != ExitNotReady {
		t.Fatalf("no session = %d", got)
	}
	if got := code(e.Classify(fmt.Errorf("w: %w", meta.ErrUnconfirmed))); got != ExitUnconfirmed {
		t.Fatalf("unconfirmed = %d", got)
	}
	if e.Classify(nil) != nil {
		t.Fatal("nil stays nil")
	}
}

func TestResolve(t *testing.T) {
	e := env(t)
	_ = e.DB.UpsertContact(store.Contact{ID: "11111", Name: "Ana"})
	_ = e.DB.UpsertContact(store.Contact{ID: "22222", Name: "Ana B"})
	_ = e.DB.UpsertChat(store.Chat{ID: "11111"})
	_ = e.DB.UpsertChat(store.Chat{ID: "22222"})
	if c, err := e.Resolve("99999", 0); err != nil || !c.E2EE || c.ID != "99999" {
		t.Fatalf("a bare unknown id becomes a new encrypted DM: %+v %v", c, err)
	}
	if _, err := e.Resolve("zed", 0); code(err) != ExitNoChat {
		t.Fatalf("unknown name = %v", err)
	}
	if _, err := e.Resolve("an", 0); code(err) != ExitNoChat {
		t.Fatalf("ambiguous name = %v", err)
	}
	if c, err := e.Resolve("an", 1); err != nil || c.ID == "" {
		t.Fatalf("pick = %+v %v", c, err)
	}
}

func TestSaveMedia(t *testing.T) {
	dir := t.TempDir()
	p, err := SaveMedia(dir, filepath.Join(dir, "out")+"/", "a/b.txt", []byte("x"))
	if err != nil || filepath.Base(p) != "a_b.txt" {
		t.Fatalf("dir output: %q %v", p, err)
	}
	p, _ = SaveMedia(dir, "", "f.bin", []byte("y"))
	if filepath.Dir(p) != filepath.Join(dir, "media") {
		t.Fatalf("default dir: %q", p)
	}
	p, _ = SaveMedia(dir, filepath.Join(dir, "exact.bin"), "ignored", []byte("z"))
	if b, _ := os.ReadFile(p); string(b) != "z" || filepath.Base(p) != "exact.bin" {
		t.Fatalf("file output: %q", p)
	}
}

func TestAbsolutize(t *testing.T) {
	cwd, _ := os.Getwd()
	r := Request{File: "rel/a.png", Output: "out/"}
	if err := r.Absolutize(); err != nil {
		t.Fatal(err)
	}
	if r.File != filepath.Join(cwd, "rel/a.png") || r.Output != filepath.Join(cwd, "out")+"/" {
		t.Fatalf("paths must be absolute and keep the directory slash: %+v", r)
	}
	r = Request{}
	_ = r.Absolutize()
	if r.File != "" || r.Output != "" {
		t.Fatalf("empty paths stay empty: %+v", r)
	}
}

func TestResolveSendIsExact(t *testing.T) {
	e := env(t)
	_ = e.DB.UpsertContact(store.Contact{ID: "11111", Name: "Ana Lopez"})
	_ = e.DB.UpsertChat(store.Chat{ID: "11111", E2EE: true})
	if _, err := e.ResolveSend("Ana", 0); code(err) != ExitNoChat {
		t.Fatalf("a fragment must not resolve a send target: %v", err)
	}
	if _, err := e.ResolveSend("", 0); code(err) != ExitNoChat {
		t.Fatalf("an empty target must not resolve: %v", err)
	}
	if c, err := e.ResolveSend("ana lopez", 0); err != nil || c.ID != "11111" {
		t.Fatalf("exact name: %+v %v", c, err)
	}
}

// Bad input is refused before the pacing sleep and leaves the send clock alone.
func TestPerformValidatesBeforePacing(t *testing.T) {
	e := env(t)
	e.Spacing = pace.Range{Min: time.Hour, Max: time.Hour}
	_ = e.DB.UpsertChat(store.Chat{ID: "11111", E2EE: true})
	_ = pace.Stamp(e.DB)
	before := e.DB.State("last_send_ms")
	for name, r := range map[string]Request{
		"missing file":   {Op: "send_file", To: "11111", File: "/nonexistent/x.png"},
		"bad --as":       {Op: "send_file", To: "11111", File: os.Args[0], As: "gif"},
		"unknown reply":  {Op: "send_text", To: "11111", Text: "x", ReplyTo: "nope"},
		"unknown target": {Op: "send_react", To: "11111", MsgID: "nope", Emoji: "x"},
		"unknown op":     {Op: "wat", To: "11111"},
	} {
		done := make(chan error, 1)
		go func() { _, err := e.Perform(context.Background(), nil, r); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("%s: must fail", name)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: slept in the pacing wait before refusing", name)
		}
	}
	if e.DB.State("last_send_ms") != before {
		t.Fatal("a refused send must not move the send clock")
	}
}

// A call that ends in a cooldown tells the daemon to close its sockets; the answer carries exit 5.
func TestDaemonStopsOnCooldown(t *testing.T) {
	e := env(t)
	_ = e.DB.UpsertChat(store.Chat{ID: "11111", E2EE: true})
	stopped := 0
	h := e.Daemon(nil, func() { stopped++ })
	args, _ := json.Marshal(Request{To: "11111", File: "/nonexistent/x.png"}) // refused before any network use
	if _, c, err := h(context.Background(), delegate.Request{Op: "send_file", Args: args}); err == nil || c == ExitBlocked || stopped != 0 {
		t.Fatalf("no cooldown: the daemon keeps running (code %d, err %v, stopped %d)", c, err, stopped)
	}
	_ = pace.Set(e.DB, "rate-overlimit")
	if _, c, err := h(context.Background(), delegate.Request{Op: "send_file", Args: args}); err == nil || c != ExitBlocked || stopped != 1 {
		t.Fatalf("cooldown: want exit 5 and a stop signal (code %d, err %v, stopped %d)", c, err, stopped)
	}
}

// Chaos matrix: every upstream refusal maps to its documented exit code, and only a block starts the cooldown.
func TestClassifyEveryUpstreamRefusal(t *testing.T) {
	blocks := map[string]error{
		"checkpoint": httpclient.ErrCheckpointRequired, "challenge": httpclient.ErrChallengeRequired,
		"consent": httpclient.ErrConsentRequired, "suspended": httpclient.ErrAccountSuspended,
		"rate limited": httpclient.ErrRateLimited, "iq rate": whatsmeow.ErrIQRateOverLimit, "banned": meta.ErrBanned,
	}
	for name, cause := range blocks {
		e := env(t)
		if got := code(e.Classify(fmt.Errorf("fetch: %w", cause))); got != ExitBlocked {
			t.Fatalf("%s: exit %d, want %d", name, got, ExitBlocked)
		}
		if until, _ := pace.Active(e.DB); until.IsZero() {
			t.Fatalf("%s: the block must start the cooldown", name)
		}
	}
	dead := map[string]error{
		"token invalidated": httpclient.ErrTokenInvalidated, "user id zero": httpclient.ErrUserIDIsZero,
		"icdc": messagix.ErrICDCUnauthorized, "no session": meta.ErrNoSession,
	}
	for name, cause := range dead {
		e := env(t)
		if got := code(e.Classify(fmt.Errorf("fetch: %w", cause))); got != ExitNotReady {
			t.Fatalf("%s: exit %d, want %d", name, got, ExitNotReady)
		}
		if until, _ := pace.Active(e.DB); !until.IsZero() {
			t.Fatalf("%s: a dead session is not a block; no cooldown", name)
		}
	}
	e := env(t)
	unknown := errors.New("connection reset")
	if e.Classify(unknown) != unknown { // stays a plain error, which main maps to exit 1
		t.Fatal("an unknown error must pass through unclassified")
	}
	if until, _ := pace.Active(e.DB); !until.IsZero() {
		t.Fatal("an unknown error must not start the cooldown")
	}
}

func TestOnlyANewerSessionOfTheSameAccountHelps(t *testing.T) {
	full := map[string]string{"c_user": "100", "xs": "new", "datr": "d"}
	dir := t.TempDir()
	if !usable(full, dir) {
		t.Fatal("a full session helps a store with none")
	}
	if usable(map[string]string{"c_user": "100", "xs": "new"}, dir) {
		t.Fatal("a session without datr is incomplete")
	}
	if err := os.WriteFile(filepath.Join(dir, "session.json"), []byte(`{"cookies":{"xs":"old"},"user_id":100}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !usable(full, dir) {
		t.Fatal("same account, different xs, helps")
	}
	if usable(map[string]string{"c_user": "100", "xs": "old", "datr": "d"}, dir) {
		t.Fatal("the xs that just failed cannot help")
	}
	if usable(map[string]string{"c_user": "200", "xs": "new", "datr": "d"}, dir) {
		t.Fatal("another account's session is never used")
	}
}
