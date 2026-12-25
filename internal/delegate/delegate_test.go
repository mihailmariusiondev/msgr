package delegate

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if Alive(dir) {
		t.Fatal("nothing listens yet")
	}
	if _, err := Call(context.Background(), dir, "x", nil, time.Second); !errors.Is(err, ErrNoDaemon) {
		t.Fatalf("want ErrNoDaemon, got %v", err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go Serve(ctx, dir, func(_ context.Context, r Request) (any, int, error) {
		switch r.Op {
		case "ping":
			return "pong", 0, nil
		case "echo":
			var in map[string]string
			_ = json.Unmarshal(r.Args, &in)
			return in, 0, nil
		}
		return nil, 5, errors.New("blocked")
	})
	for range 50 {
		if Alive(dir) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	raw, err := Call(ctx, dir, "echo", map[string]string{"a": "b"}, time.Second)
	if err != nil || string(raw) != `{"a":"b"}` {
		t.Fatalf("echo = %s %v", raw, err)
	}
	_, err = Call(ctx, dir, "boom", nil, time.Second)
	var rem *Remote
	if !errors.As(err, &rem) || rem.Code != 5 || rem.Msg != "blocked" {
		t.Fatalf("remote error = %v", err)
	}
}

func TestNoAnswerAndExpiry(t *testing.T) {
	dir := t.TempDir()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var ran atomic.Int32
	release := make(chan struct{})
	go Serve(ctx, dir, func(c context.Context, r Request) (any, int, error) {
		switch r.Op {
		case "ping":
			return "pong", 0, nil
		case "hang":
			<-c.Done()
			return nil, 1, errors.New("stopped")
		}
		ran.Add(1)
		<-release
		return "done", 0, nil
	})
	for range 50 {
		if Alive(dir) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// 1st call occupies the daemon; the caller times out after 150 ms -> ErrNoAnswer (exit 6 upstream), not a plain error.
	if _, err := Call(ctx, dir, "send", nil, 150*time.Millisecond); !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("timeout must be ErrNoAnswer, got %v", err)
	}
	if !Alive(dir) {
		t.Fatal("a daemon busy with another request is running")
	}
	// 2nd call queues behind it and also gives up; the daemon must then drop it instead of running it late.
	if _, err := Call(ctx, dir, "send", nil, 100*time.Millisecond); !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("queued call must be ErrNoAnswer, got %v", err)
	}
	close(release)
	time.Sleep(300 * time.Millisecond)
	if n := ran.Load(); n != 1 {
		t.Fatalf("the expired request ran anyway: handler ran %d times", n)
	}
	// Ctrl+C: a cancelled ctx ends the wait at once even without a timeout.
	cctx, cancel := context.WithCancel(ctx)
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	if _, err := Call(cctx, dir, "hang", nil, 0); !errors.Is(err, ErrNoAnswer) || time.Since(start) > 2*time.Second {
		t.Fatalf("cancel must end the wait promptly: %v after %v", err, time.Since(start))
	}
}
