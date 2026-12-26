// Package delegate lets a short-lived msgr command hand its network work to the running `msgr sync --follow`,
// so the account never holds a second connection. Transport: one JSON line each way over a unix socket in the store dir.
package delegate

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"
)

// Request is one delegated action.
type Request struct {
	Op        string          `json:"op"`
	Args      json.RawMessage `json:"args"`
	ExpiresAt int64           `json:"expires_at,omitempty"` // unix ms; the daemon drops a request the caller already gave up on
}

// Response is its outcome. Code mirrors the CLI exit code on failure.
type Response struct {
	OK     bool            `json:"ok"`
	Error  string          `json:"error,omitempty"`
	Code   int             `json:"code,omitempty"`
	Reason string          `json:"reason,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// Handler runs one request inside the daemon.
type Handler func(ctx context.Context, req Request) (any, int, error)

func sockPath(dir string) string { return filepath.Join(dir, "delegate.sock") }

// Serve listens until ctx ends. Requests run one at a time, which also serialises sends.
func Serve(ctx context.Context, dir string, h Handler) error {
	p := sockPath(dir)
	_ = os.Remove(p) // the store lock guarantees no other daemon owns it
	ln, err := net.Listen("unix", p)
	if err != nil {
		return err
	}
	_ = os.Chmod(p, 0o600)
	go func() { <-ctx.Done(); ln.Close(); os.Remove(p) }()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		serveOne(ctx, conn, h)
	}
}

func serveOne(ctx context.Context, conn net.Conn, h Handler) {
	defer conn.Close()
	var req Request
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&req); err != nil {
		return
	}
	if req.ExpiresAt > 0 && time.Now().UnixMilli() >= req.ExpiresAt {
		_ = json.NewEncoder(conn).Encode(Response{Error: "request expired before the daemon ran it, nothing was done", Code: 1})
		return
	}
	res, code, err := h(ctx, req)
	resp := Response{OK: err == nil}
	if err != nil {
		resp.Error, resp.Code = err.Error(), code
		var r interface{ ReasonCode() string }
		if errors.As(err, &r) {
			resp.Reason = r.ReasonCode()
		}
	} else if b, merr := json.Marshal(res); merr == nil {
		resp.Result = b
	}
	_ = json.NewEncoder(conn).Encode(resp)
}

// ErrNoDaemon means nothing answers on the socket.
var ErrNoDaemon = errors.New("no sync daemon running")

// Alive reports whether a daemon is running: it answers a ping, or it is busy with another request and does not answer in time.
func Alive(dir string) bool {
	_, err := Call(context.Background(), dir, "ping", nil, 2*time.Second)
	return !errors.Is(err, ErrNoDaemon)
}

// ErrNoAnswer means the request was written to the daemon but no answer came back (timeout, Ctrl+C, daemon gone):
// the action may or may not have happened, so callers must not retry blindly.
var ErrNoAnswer = errors.New("the sync daemon did not answer; the action may or may not have happened")

// Remote is an error returned by the daemon, carrying its exit code.
type Remote struct {
	Msg    string
	Code   int
	Reason string // the handler error's ReasonCode, when it has one
}

func (r *Remote) Error() string { return r.Msg }

// Call sends one request and waits up to wait (0 = no limit) for the answer; ctx cancellation also ends the wait.
// Once the request is written, every failure is ErrNoAnswer.
func Call(ctx context.Context, dir, op string, args any, wait time.Duration) (json.RawMessage, error) {
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "unix", sockPath(dir))
	if err != nil {
		return nil, ErrNoDaemon
	}
	defer conn.Close()
	req := Request{Op: op}
	req.Args, _ = json.Marshal(args)
	if wait > 0 {
		_ = conn.SetDeadline(time.Now().Add(wait))
		req.ExpiresAt = time.Now().Add(wait).UnixMilli()
	}
	defer context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })()
	if err = json.NewEncoder(conn).Encode(req); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoAnswer, err)
	}
	var resp Response
	if err = json.NewDecoder(bufio.NewReader(conn)).Decode(&resp); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoAnswer, err)
	}
	if !resp.OK {
		return nil, &Remote{resp.Error, resp.Code, resp.Reason}
	}
	return resp.Result, nil
}
