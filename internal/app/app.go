// Package app runs msgr's actions against one account store. The CLI and the sync daemon (for delegated sends) share it.
package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/mihailmariusiondev/msgr/internal/chrome"
	"github.com/mihailmariusiondev/msgr/internal/delegate"
	"github.com/mihailmariusiondev/msgr/internal/lock"
	"github.com/mihailmariusiondev/msgr/internal/meta"
	"github.com/mihailmariusiondev/msgr/internal/pace"
	"github.com/mihailmariusiondev/msgr/internal/store"
)

// Exit codes (msgr --help lists them).
const (
	ExitFailed      = 1
	ExitUsage       = 2
	ExitNotReady    = 3 // not logged in or cookies dead
	ExitNoChat      = 4
	ExitBlocked     = 5 // cooldown, checkpoint, rate limit, read-only
	ExitUnconfirmed = 6 // written to the wire, no acknowledgement: do not retry blindly
	ExitNotBuilt    = 7
)

// ExitError carries the process exit code.
type ExitError struct {
	Code   int
	Err    error
	Reason string // why, for scripts: exit 5 alone cannot tell a Meta block from a busy store (cooldown, read-only, busy, blocked)
	Data   any    // what the command could still report (doctor's checks); goes into the failure envelope's data
}

func (e *ExitError) Error() string { return e.Err.Error() }
func (e *ExitError) Unwrap() error { return e.Err }

// ReasonCode lets the sync daemon send Reason back with the message and code (delegate.Remote).
func (e *ExitError) ReasonCode() string { return e.Reason }

// Exit wraps err with a code.
func Exit(code int, format string, a ...any) error {
	return &ExitError{Code: code, Err: fmt.Errorf(format, a...)}
}

// Env is one account's store.
type Env struct {
	Dir      string
	DB       *store.DB
	Log      zerolog.Logger
	ReadOnly bool
	Spacing  pace.Range
	Recheck  bool // WithSession must ask Facebook instead of trusting the cached state (auth status --check)
}

// Open opens (creating) the store dir and messages.db.
func Open(dir string, log zerolog.Logger, readOnly bool, spacing pace.Range) (*Env, error) {
	db, err := store.Open(dir)
	if err != nil {
		return nil, err
	}
	return &Env{Dir: dir, DB: db, Log: log, ReadOnly: readOnly, Spacing: spacing}, nil
}

// CheckWritable refuses network or store writes in read-only mode.
func (e *Env) CheckWritable() error {
	if e.ReadOnly {
		return &ExitError{Code: ExitBlocked, Err: errors.New("read-only mode: refusing to write"), Reason: "read-only"}
	}
	return nil
}

// CheckCooldown refuses network use while a cooldown runs.
func (e *Env) CheckCooldown() error {
	if until, why := pace.Active(e.DB); !until.IsZero() {
		end := pace.Date(until)
		if end != "" {
			end = " until " + end
		}
		return &ExitError{Code: ExitBlocked, Err: fmt.Errorf("cooldown%s (%s): resolve it in the official app, then `msgr cooldown --clear`", end, why), Reason: "cooldown"}
	}
	return nil
}

// Classify turns a transport error into an exit code and starts the cooldown when Meta blocked us.
func (e *Env) Classify(err error) error {
	var ee *ExitError
	switch {
	case err == nil, errors.As(err, &ee):
		return err
	case meta.Blocked(err):
		_ = pace.Set(e.DB, err.Error())
		return &ExitError{Code: ExitBlocked, Err: fmt.Errorf("%w (cooldown 12 h started)", err), Reason: "blocked"}
	case meta.LoggedOut(err), errors.Is(err, meta.ErrNoSession):
		return &ExitError{Code: ExitNotReady, Err: err}
	case errors.Is(err, meta.ErrUnconfirmed):
		return &ExitError{Code: ExitUnconfirmed, Err: err}
	case errors.Is(err, sql.ErrNoRows):
		return &ExitError{Code: ExitNoChat, Err: err}
	}
	return err
}

// ClassifyWrite is Classify for an action that may have written: once its request left and no answer proved a refusal, every failure is unconfirmed,
// the block that answered it and a local error after it included. A block still starts the cooldown.
func (e *Env) ClassifyWrite(s interface{ Wrote() bool }, err error) error {
	if err == nil || !s.Wrote() {
		return e.Classify(err)
	}
	if !errors.Is(err, meta.ErrUnconfirmed) {
		err = fmt.Errorf("%w: %w", meta.ErrUnconfirmed, err)
	}
	if meta.Blocked(err) {
		_ = pace.Set(e.DB, err.Error())
		err = fmt.Errorf("%w (cooldown 12 h started)", err)
	}
	return &ExitError{Code: ExitUnconfirmed, Err: err}
}

// Resolve finds the chat a read command talks about (id, name or name fragment).
func (e *Env) Resolve(q string, pick int) (store.Chat, error) { return e.resolve(q, pick, false) }

// ResolveSend is Resolve for commands that write to Messenger: only an id or the exact name counts, never a fragment.
// A bare Facebook id that is not stored yet becomes a new encrypted DM.
func (e *Env) ResolveSend(q string, pick int) (store.Chat, error) { return e.resolve(q, pick, true) }

func (e *Env) resolve(q string, pick int, exact bool) (store.Chat, error) {
	c, many, err := e.DB.ResolveChat(q, pick, exact)
	switch {
	case err == nil:
		return c, nil
	case errors.Is(err, store.ErrAmbiguous):
		var sb strings.Builder
		for i, m := range many {
			fmt.Fprintf(&sb, "\n  %d. %s (%s)", i+1, m.Name, m.ID)
		}
		return store.Chat{}, Exit(ExitNoChat, "%q matches several chats, use --pick N or the id:%s", q, sb.String())
	case errors.Is(err, sql.ErrNoRows):
		if isID(q) {
			return store.Chat{ID: q, Kind: "dm", E2EE: true}, nil
		}
		if exact {
			return store.Chat{}, Exit(ExitNoChat, "no chat has the id or exact name %q (sends never guess from a fragment; run `msgr sync --once`, or pass a Facebook id)", q)
		}
		return store.Chat{}, Exit(ExitNoChat, "no chat matches %q (run `msgr sync --once`, or pass a Facebook id)", q)
	}
	return store.Chat{}, err
}

func isID(s string) bool {
	if len(s) < 5 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// LockError is a failed lock.Acquire: only a held lock is "busy" (worth a retry), a cancellation or a permission error is not.
func LockError(err error) error {
	if errors.Is(err, lock.ErrBusy) {
		return &ExitError{Code: ExitBlocked, Err: err, Reason: "busy"}
	}
	return err
}

// WithSession locks the store, opens the session and runs fn, then saves and closes.
func (e *Env) WithSession(ctx context.Context, wait time.Duration, fn func(*meta.Session) error) error {
	if err := e.CheckCooldown(); err != nil {
		return err
	}
	l, err := lock.Acquire(ctx, e.Dir, wait)
	if err != nil {
		return LockError(err)
	}
	defer l.Release()
	s, err := meta.Open(ctx, e.Dir, e.DB, e.Log)
	if errors.Is(err, meta.ErrNoSession) { // no session yet: the user's Chrome, once
		if ns, ok, lerr := e.fromChrome(ctx); ok {
			s, err = ns, lerr
			return e.run(ctx, s, err, true, fn)
		}
	}
	return e.run(ctx, s, err, false, fn)
}

func (e *Env) run(ctx context.Context, s *meta.Session, err error, fresh bool, fn func(*meta.Session) error) error {
	if err != nil {
		return e.Classify(err)
	}
	if !fresh {
		if perr := s.Prepare(ctx, e.Recheck); perr != nil {
			if !meta.LoggedOut(perr) {
				s.Close()
				return e.Classify(perr)
			}
			s.Discard() // dead cookies: the user's Chrome's newer ones, once
			ns, ok, lerr := e.fromChrome(ctx)
			if !ok {
				return e.Classify(perr)
			}
			if lerr != nil {
				return e.Classify(lerr)
			}
			s = ns
		}
	}
	err = fn(s)
	// Facebook wants the page loaded again. Every run that synced saves the old page with a new date, so it would never expire by itself.
	if !fresh && meta.StalePage(err) && !s.Wrote() {
		s.Close()
		if s, err = meta.Open(ctx, e.Dir, e.DB, e.Log); err != nil {
			return e.Classify(err)
		}
		s.Saved.State = nil // a run that never syncs would save the old page again
		if err = s.Prepare(ctx, true); err == nil {
			err = fn(s)
		}
	}
	// Cached state is trusted for 24 h, so dead cookies first show up as a refused socket. No socket was ever up, so nothing was sent:
	// the user's Chrome's newer session gets one more run (a write that reached Facebook never lands here).
	if err != nil && !fresh && meta.LoggedOut(err) && !s.EverConnected() {
		s.Close()
		ns, ok, lerr := e.fromChrome(ctx)
		if !ok {
			return e.Classify(err)
		}
		if lerr != nil {
			return e.Classify(lerr)
		}
		defer ns.Close()
		return e.Classify(fn(ns))
	}
	s.Close()
	return e.Classify(err)
}

// fromChrome logs in with the Facebook cookies of the user's Chrome profile files (no browser is started). ok is false, and nothing was tried,
// when the store is read-only, the profile has no session, it holds the one that just failed, or it belongs to another account than the store's.
func (e *Env) fromChrome(ctx context.Context) (s *meta.Session, ok bool, err error) {
	if e.ReadOnly {
		return nil, false, nil
	}
	jar, cerr := chrome.Cookies(chrome.Profile(), "facebook.com")
	if cerr != nil || !usable(jar, e.Dir) {
		return nil, false, nil
	}
	s, err = meta.Login(ctx, e.Dir, e.DB, e.Log, meta.KeepCookies(jar))
	return s, true, err
}

// usable says whether a profile's cookies can help: a full session, and for a store that has one, the same account with a different xs.
func usable(jar map[string]string, dir string) bool {
	if jar["c_user"] == "" || jar["xs"] == "" || jar["datr"] == "" {
		return false
	}
	if old, err := meta.LoadSaved(dir); err == nil {
		return fmt.Sprint(old.UserID) == jar["c_user"] && old.Cookies["xs"] != jar["xs"]
	}
	return true
}

// Request is one network action; it is also the delegate wire format.
type Request struct {
	Op       string   `json:"op"` // send_text send_file send_react send_edit send_unsend send_remove download create_group mark_read accept mute chat_delete group_* block search disappear
	To       string   `json:"to"`
	Pick     int      `json:"pick,omitempty"`
	Text     string   `json:"text,omitempty"`
	File     string   `json:"file,omitempty"`
	Caption  string   `json:"caption,omitempty"`
	Filename string   `json:"filename,omitempty"`
	Mime     string   `json:"mime,omitempty"`
	As       string   `json:"as,omitempty"`
	ReplyTo  string   `json:"reply_to,omitempty"`
	MsgID    string   `json:"msg_id,omitempty"`
	Emoji    string   `json:"emoji,omitempty"`
	Output   string   `json:"output,omitempty"`
	Part     int      `json:"part,omitempty"`    // download: which file of the message, from 1
	Spacing  string   `json:"spacing,omitempty"` // the caller's --send-spacing, when it set one
	Name     string   `json:"name,omitempty"`    // create_group: group name (25 characters at most)
	Members  []string `json:"members,omitempty"` // create_group, group_add/remove/admin, block: Facebook ids or exact chat names of the people
	Plain    bool     `json:"plain,omitempty"`   // create_group: a plain (not encrypted) group
	Revoke   bool     `json:"revoke,omitempty"`  // group_admin: take admin away; block: unblock
	Until    string   `json:"until,omitempty"`   // mute: a duration, "forever" or "off"; disappear: a duration or "off"
	Lat      float64  `json:"lat,omitempty"`     // send_location
	Lng      float64  `json:"lng,omitempty"`
}

// Absolutize makes the file paths absolute: a delegated request runs in the daemon's working directory, not the caller's.
func (r *Request) Absolutize() error {
	for _, p := range []*string{&r.File, &r.Output} {
		if *p == "" {
			continue
		}
		abs, err := filepath.Abs(*p)
		if err != nil {
			return err
		}
		if strings.HasSuffix(*p, "/") { // Abs drops the slash that marks a directory
			abs += "/"
		}
		*p = abs
	}
	return nil
}

// Result is what an action returns.
type Result struct {
	ID      string         `json:"id,omitempty"`
	Chat    string         `json:"chat,omitempty"`
	TS      string         `json:"ts,omitempty"`
	Path    string         `json:"path,omitempty"`
	Bytes   int            `json:"bytes,omitempty"`
	Files   int            `json:"files,omitempty"` // download: how many files the message has
	Waited  string         `json:"waited,omitempty"`
	People  []meta.Person  `json:"people,omitempty"`  // search
	Members []store.Member `json:"members,omitempty"` // group_info
}

// ErrMuteEncrypted: Meta accepts the mute task for an encrypted chat and ignores it (no setting comes back), so msgr refuses instead of lying.
var ErrMuteEncrypted = Exit(ExitNotBuilt, "muting an encrypted chat is not supported: Meta ignores the request (plain chats and groups can be muted)")

// ParseUntil turns a mute or disappearing-timer word into a duration: "off" is 0 and "forever" is -1.
func ParseUntil(w string) (time.Duration, error) {
	switch strings.ToLower(strings.TrimSpace(w)) {
	case "off", "0":
		return 0, nil
	case "forever":
		return -1, nil
	}
	d, err := time.ParseDuration(w)
	if err != nil || d < time.Minute {
		return 0, Exit(ExitUsage, "%q is not a duration of at least 1m (use 15m, 8h, 24h, forever or off)", w)
	}
	return d, nil
}

// Writes says whether the request changes something at Meta.
func (r Request) Writes() bool { return r.Op != "search" && r.Op != "download" && r.Op != "group_info" }

// Perform runs one request on a connected session. Whatever stops it, a panic included, ends in an error that says whether a write had left.
func (e *Env) Perform(ctx context.Context, s *meta.Session, r Request) (res Result, err error) {
	s.Begin()
	defer func() {
		if p := recover(); p != nil {
			err = e.ClassifyWrite(s, fmt.Errorf("unexpected failure: %v", p))
		}
	}()
	res, err = e.perform(ctx, s, r)
	return res, e.ClassifyWrite(s, err)
}

// perform: cooldown check, pacing for sends, the action itself.
func (e *Env) perform(ctx context.Context, s *meta.Session, r Request) (Result, error) {
	if err := e.CheckCooldown(); err != nil {
		return Result{}, err
	}
	if r.Op == "search" { // a read of Meta's people search: no chat
		_, done, err := s.Turn(ctx, pace.ReadGap)
		if err != nil {
			return Result{}, err
		}
		defer done()
		people, err := s.Search(ctx, r.Text)
		return Result{People: people}, e.Classify(err)
	}
	resolve := e.ResolveSend
	if r.Op == "download" {
		resolve = e.Resolve
	}
	var chat store.Chat
	var members []string
	var err error
	if r.Op == "create_group" {
		members, err = e.GroupMembers(r)
	} else {
		chat, err = resolve(r.To, r.Pick)
	}
	if err != nil {
		return Result{}, err
	}
	res := Result{Chat: chat.ID}
	if r.Op == "download" {
		m, err := e.DB.GetMessage(r.MsgID, chat.ID)
		if err != nil {
			return res, e.Classify(err)
		}
		_, done, err := s.Turn(ctx, pace.ReadGap)
		if err != nil {
			return res, err
		}
		defer done()
		return e.download(ctx, s, m, r.Output, max(r.Part, 1))
	}
	if r.Op == "group_info" { // a read: the read gap, not the send gap
		_, done, err := s.Turn(ctx, pace.ReadGap)
		if err != nil {
			return res, err
		}
		defer done()
		ms, err := s.GroupInfo(ctx, chat)
		res.Members = ms
		return res, e.Classify(err)
	}
	// Refuse bad input before the pacing sleep, so a typo costs no wait and moves no timestamp.
	var target store.Message
	switch r.Op {
	case "send_text", "send_file":
		if r.ReplyTo != "" {
			if _, err = meta.Quoted(e.DB, chat, r.ReplyTo); err != nil {
				return res, e.Classify(err)
			}
		}
		if r.Op == "send_file" {
			if err = meta.CheckFile(chat, r.File, r.As); err != nil {
				return res, err
			}
		}
	case "send_react", "send_edit", "send_unsend", "send_remove":
		if target, err = e.DB.GetMessage(r.MsgID, chat.ID); err != nil {
			return res, Exit(ExitNoChat, "message %s not found in chat %s (run `msgr sync --once`)", r.MsgID, chat.ID)
		}
	case "group_add", "group_remove", "group_admin":
		if members, err = e.PersonIDs(r.Members); err != nil {
			return res, err
		}
	case "block": // --to names the person
		if chat.Kind == "group" || chat.Kind == "marketplace" {
			return res, Exit(ExitUsage, "%q is a %s chat, not a person", r.To, chat.Kind)
		}
		members = []string{chat.ID}
	case "mute":
		if chat.E2EE {
			return res, ErrMuteEncrypted
		}
	case "send_location":
		if !chat.E2EE {
			return res, Exit(ExitUsage, "sharing a location is supported in encrypted chats only")
		}
	case "create_group", "mark_read", "accept", "chat_delete", "group_rename", "group_leave", "disappear":
	default:
		return res, Exit(ExitUsage, "unknown operation %q", r.Op)
	}
	spacing := e.Spacing
	if r.Spacing != "" {
		if sp, perr := pace.ParseRange(r.Spacing); perr == nil {
			spacing = sp
		}
	}
	if r.Op == "mark_read" || r.Op == "accept" { // not a message: the read gap, not the send gap
		spacing = pace.ReadGap
	}
	waited, done, err := s.Turn(ctx, spacing)
	if err != nil {
		return res, err
	}
	if waited > 0 {
		res.Waited = waited.Round(100 * time.Millisecond).String()
	}
	defer done() // after the attempt, so a long upload counts inside the gap
	if r.Op == "mark_read" {
		return res, s.MarkRead(ctx, chat)
	}
	if r.Op == "accept" {
		return res, s.AcceptRequest(ctx, chat)
	}
	var sent meta.Sent
	switch r.Op {
	case "send_text":
		sent, err = s.SendText(ctx, chat, r.Text, r.ReplyTo)
	case "send_file":
		sent, err = s.SendFile(ctx, chat, r.File, r.Caption, r.Filename, r.Mime, r.As, r.ReplyTo)
	case "send_react":
		sent, err = s.SendReaction(ctx, chat, target, r.Emoji)
	case "send_edit":
		sent, err = s.Edit(ctx, chat, target, r.Text)
	case "send_unsend":
		sent, err = s.Unsend(ctx, chat, target)
	case "send_remove":
		err = s.RemoveForMe(ctx, chat, target)
	case "send_location":
		sent, err = s.SendLocation(ctx, chat, r.Lat, r.Lng, r.Text)
	case "create_group":
		var c store.Chat
		if r.Plain {
			c, err = s.CreatePlainGroup(ctx, r.Name, members)
		} else {
			c, err = s.CreateGroup(ctx, r.Name, members)
		}
		if err == nil {
			res.Chat, sent = c.ID, meta.Sent{ID: c.ID, TS: time.Now()}
		}
	case "mute":
		var d time.Duration
		if d, err = ParseUntil(r.Until); err == nil {
			until := int64(d) // 0 unmutes, -1 until unmuted
			if d > 0 {
				until = time.Now().Add(d).UnixMilli()
			}
			err = s.Mute(ctx, chat, until)
		}
	case "chat_delete":
		err = s.DeleteChat(ctx, chat)
	case "group_rename":
		err = s.GroupRename(ctx, chat, r.Name)
	case "group_add", "group_remove":
		err = s.GroupMembers(ctx, chat, members, r.Op == "group_remove")
	case "group_leave":
		err = s.LeaveGroup(ctx, chat)
	case "group_admin":
		err = s.GroupAdmin(ctx, chat, members[0], r.Revoke)
	case "block":
		err = s.Block(ctx, members[0], r.Revoke)
	case "disappear":
		var d time.Duration
		if d, err = ParseUntil(r.Until); err == nil {
			err = s.SetDisappearing(ctx, chat, max(d, 0))
		}
	}
	if err != nil {
		return res, err
	}
	if !sent.TS.IsZero() {
		res.ID, res.TS = sent.ID, sent.TS.Format(time.RFC3339)
	}
	return res, nil
}

// PersonIDs resolves the people of a write (a Facebook id or the exact name of a one-to-one chat) to Facebook ids.
func (e *Env) PersonIDs(who []string) ([]string, error) {
	if len(who) == 0 {
		return nil, Exit(ExitUsage, "name at least one person (--member)")
	}
	ids := make([]string, 0, len(who))
	for _, m := range who {
		c, err := e.ResolveSend(m, 0)
		if err != nil {
			return nil, err
		}
		if c.Kind == "group" || c.Kind == "marketplace" {
			return nil, Exit(ExitUsage, "%q is a %s chat, not a person", m, c.Kind)
		}
		ids = append(ids, c.ID)
	}
	return ids, nil
}

// GroupMembers checks a create_group request and returns the member ids (an id, or the exact name of a one-to-one chat).
func (e *Env) GroupMembers(r Request) ([]string, error) {
	if n := len([]rune(r.Name)); n == 0 || n > 25 {
		return nil, Exit(ExitUsage, "a group name needs 1 to 25 characters (Meta refuses longer ones)")
	}
	return e.PersonIDs(r.Members)
}

// StrangerMembers are the members (ids from GroupMembers) with no one-to-one chat in the local store. Meta files a group made by someone
// with no relation to a member as a message request for that member, and holds its encrypted messages until it is accepted.
// A stored chat is no proof of friendship, and a missing one no proof of the opposite: it is only what msgr can see.
func (e *Env) StrangerMembers(ids []string) []string {
	var out []string
	for _, id := range ids {
		if c, _, err := e.DB.ResolveChat(id, 0, true); err != nil || c.Kind != "dm" {
			out = append(out, id)
		}
	}
	return out
}

func (e *Env) download(ctx context.Context, s *meta.Session, m store.Message, output string, part int) (Result, error) {
	data, name, n, err := s.Download(ctx, m, part)
	if err != nil {
		return Result{}, e.Classify(err)
	}
	path, err := SaveMedia(e.Dir, output, name, data)
	if err != nil {
		return Result{}, err
	}
	return Result{ID: m.ID, Chat: m.ChatID, Path: path, Bytes: len(data), Files: n}, nil
}

// SaveMedia writes data to output (a file; a directory when it exists or ends in "/"), else to <store>/media/.
func SaveMedia(storeDir, output, name string, data []byte) (string, error) {
	path := output
	st, err := os.Stat(output)
	if output == "" || strings.HasSuffix(output, "/") || (err == nil && st.IsDir()) {
		dir := output
		if dir == "" {
			dir = filepath.Join(storeDir, "media")
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		path = filepath.Join(dir, strings.ReplaceAll(name, "/", "_"))
	}
	return path, os.WriteFile(path, data, 0o600)
}

// Daemon returns the delegate handler for `sync --follow`: delegated actions run on its live session.
// onBlock is called when a cooldown is running after an action, so the daemon can close both sockets.
func (e *Env) Daemon(s *meta.Session, onBlock func()) delegate.Handler {
	return func(ctx context.Context, req delegate.Request) (any, int, error) {
		if req.Op == "ping" {
			return "pong", 0, nil
		}
		var r Request
		if err := json.Unmarshal(req.Args, &r); err != nil {
			return nil, ExitUsage, err
		}
		r.Op = req.Op
		res, err := e.Perform(ctx, s, r)
		if until, _ := pace.Active(e.DB); !until.IsZero() {
			onBlock()
		}
		if err != nil {
			code := ExitFailed
			var ee *ExitError
			if errors.As(err, &ee) {
				code = ee.Code
			}
			return nil, code, err
		}
		return res, 0, nil
	}
}
