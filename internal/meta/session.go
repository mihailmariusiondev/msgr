// Package meta wires the two Meta transports of one account: LightSpeed (messagix) for the
// inbox, contacts and non-encrypted chats, and Armadillo over whatsmeow for end-to-end encrypted chats.
// The wiring follows mautrix-meta's pkg/connector/client.go (AGPL-3.0-or-later), minus the Matrix bridge.
package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exhttp"
	"go.mau.fi/whatsmeow"
	armadillo "go.mau.fi/whatsmeow/proto"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"

	"github.com/mihailmariusiondev/msgr/internal/pace"
	mstore "github.com/mihailmariusiondev/msgr/internal/store"
)

// ErrNoSession means auth login has not been run for this store.
var ErrNoSession = errors.New("not logged in: run `msgr auth login`")

// Saved is session.json (0600): the pasted cookies plus what makes restarts cheap.
type Saved struct {
	Cookies  map[string]string `json:"cookies"`
	UserID   int64             `json:"user_id"`
	Name     string            `json:"name"`
	DeviceID uint16            `json:"wa_device_id,omitempty"`
	State    json.RawMessage   `json:"state,omitempty"` // messagix DumpState, valid 24 h
	SavedAt  time.Time         `json:"saved_at"`
}

// LoadSaved reads session.json.
func LoadSaved(dir string) (*Saved, error) {
	b, err := os.ReadFile(filepath.Join(dir, "session.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoSession
	} else if err != nil {
		return nil, err
	}
	var s Saved
	return &s, json.Unmarshal(b, &s)
}

func (s *Saved) write(dir string) error {
	s.SavedAt = time.Now()
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "session.json.tmp")
	if err = os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "session.json"))
}

// Session is one logged-in account with its two transports.
type Session struct {
	Saved *Saved
	DB    *mstore.DB

	// Notify, when set, is called for every message stored from a live event.
	Notify func(mstore.Message)

	dir  string
	log  zerolog.Logger
	cli  *messagix.Client
	cont *sqlstore.Container
	dev  *store.Device
	wa   *whatsmeow.Client

	mu        sync.Mutex
	lsReady   chan struct{}
	waReady   chan struct{}
	permanent chan error
	lsOnce    sync.Once
	lsDial    sync.Once
	lsDialErr error
	dialLS    func(context.Context) error                                   // s.cli.Connect; a field so a test can count the calls
	exec      func(context.Context, ...socket.Task) (*table.LSTable, error) // s.cli.ExecuteTasks, a field for the same reason
	sendFB    sendFB                                                        // s.wa.SendFBMessage, likewise
	wrote     bool                                                          // see wire
	waOnce    sync.Once
	lastTable atomicTime
	asked     sync.Map                   // person ids whose name was already requested in this process
	folderAt  sync.Map                   // parent thread key -> when its folder was last refetched
	line      sync.Mutex                 // the one line of network requests: see Turn
	bg        chan func(context.Context) // background reads waiting for their turn: see background
	bgOnce    sync.Once
	bgStop    context.CancelFunc
}

type sendFB func(context.Context, waTypes.JID, armadillo.RealMessageApplicationSub, *waMsgApplication.MessageApplication_Metadata, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)

type atomicTime struct {
	mu sync.Mutex
	t  time.Time
}

func (a *atomicTime) Set(t time.Time) { a.mu.Lock(); a.t = t; a.mu.Unlock() }
func (a *atomicTime) Get() time.Time  { a.mu.Lock(); defer a.mu.Unlock(); return a.t }

// Open reads session.json and builds both clients without touching the network.
func Open(ctx context.Context, dir string, db *mstore.DB, log zerolog.Logger) (*Session, error) {
	saved, err := LoadSaved(dir)
	if err != nil {
		return nil, err
	}
	return newSession(ctx, dir, db, log, saved)
}

func newSession(ctx context.Context, dir string, db *mstore.DB, log zerolog.Logger, saved *Saved) (*Session, error) {
	c := &cookies.Cookies{Platform: types.Facebook}
	vals := make(map[cookies.MetaCookieName]string, len(saved.Cookies))
	for k, v := range saved.Cookies {
		vals[cookies.MetaCookieName(k)] = v
	}
	c.UpdateValues(vals)
	if miss := c.GetMissingCookieNames(); len(miss) > 0 {
		return nil, fmt.Errorf("session.json lacks cookies %v: run `msgr auth login` again", miss)
	}
	devPath := filepath.Join(dir, "device.db")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := mstore.Private(devPath); err != nil { // the Signal keys: never create them wider than 0600
		return nil, err
	}
	cont, err := sqlstore.New(ctx, "sqlite3", "file:"+devPath+"?_foreign_keys=on&_busy_timeout=10000", nil)
	if err != nil {
		return nil, fmt.Errorf("open device.db: %w", err)
	}
	for _, sfx := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(devPath+sfx, 0o600)
	}
	s := &Session{
		Saved: saved, DB: db, dir: dir, log: log, cont: cont,
		lsReady: make(chan struct{}), waReady: make(chan struct{}), permanent: make(chan error, 1),
	}
	s.cli = messagix.NewClient(c, log.With().Str("component", "messagix").Logger(), &messagix.Config{ClientSettings: exhttp.SensibleClientSettings})
	s.cli.SetEventHandler(s.onLS)
	s.dialLS, s.exec = s.cli.Connect, s.cli.ExecuteTasks
	return s, nil
}

// SelfID is this account's Facebook id as a string.
func (s *Session) SelfID() string { return strconv.FormatInt(s.Saved.UserID, 10) }

// Prepare loads the cached state (under 24 h old) or, failing that, the Messenger page; either way the client
// then holds the keys needed for E2EE and LightSpeed. fresh skips the cache, so Facebook is always asked
// (`auth status --check` must not pass on an old cache while the cookies are dead).
func (s *Session) Prepare(ctx context.Context, fresh bool) error {
	if !fresh && len(s.Saved.State) > 0 {
		err := s.cli.LoadState(s.Saved.State)
		if err == nil {
			return nil
		}
		s.log.Info().Err(err).Msg("cached state unusable, loading the messages page")
	}
	user, tbl, err := s.cli.LoadMessagesPage(ctx)
	if err != nil {
		return err
	}
	if user.GetFBID() != s.Saved.UserID {
		return fmt.Errorf("cookies belong to %d, not %d", user.GetFBID(), s.Saved.UserID)
	}
	s.Saved.Name = user.GetName()
	if tbl != nil {
		s.handleTable(tbl)
	}
	return nil
}

// ConnectLS opens the LightSpeed socket and waits until it is synced.
// Only the first call dials: messagix's Connect cancels the running connection loop and rebinds it to the new ctx, so a
// second call from a delegated send would tie the daemon's socket to that request and kill it when the request ends.
func (s *Session) ConnectLS(ctx context.Context) error {
	s.lsDial.Do(func() { s.lsDialErr = s.dialLS(ctx) })
	if s.lsDialErr != nil {
		return s.lsDialErr
	}
	select {
	case <-s.lsReady:
		return nil
	case err := <-s.permanent:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(60 * time.Second):
		return errors.New("timed out waiting for the LightSpeed socket")
	}
}

// ConnectE2EE registers the encrypted-chat device once, then opens the E2EE socket and waits for it.
func (s *Session) ConnectE2EE(ctx context.Context) error {
	if s.wa != nil {
		return nil
	}
	if err := s.ensureDevice(ctx); err != nil {
		return err
	}
	wa, err := s.cli.PrepareE2EEClient()
	if err != nil {
		return err
	}
	wa.SynchronousAck = true
	wa.EnableDecryptedEventBuffer = true
	// messagix turns both on: retry forever, also on the very first connect. A few tries, then stop and report.
	wa.InitialAutoReconnect = false
	wa.AutoReconnectHook = func(err error) bool { return s.mayReconnect(err, wa.AutoReconnectErrors) }
	wa.AddEventHandlerWithSuccessStatus(s.onE2EE)
	if err = wa.Connect(); err != nil {
		return fmt.Errorf("connect e2ee socket: %w", err)
	}
	s.wa, s.sendFB = wa, wa.SendFBMessage
	select {
	case <-s.waReady:
		return nil
	case err := <-s.permanent:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(60 * time.Second):
		return errors.New("timed out waiting for the E2EE socket")
	}
}

func (s *Session) ensureDevice(ctx context.Context) error {
	if s.dev == nil && s.Saved.DeviceID != 0 {
		dev, err := s.cont.GetDevice(ctx, waTypes.JID{User: s.SelfID(), Device: s.Saved.DeviceID, Server: waTypes.MessengerServer})
		if err != nil {
			return fmt.Errorf("read device.db: %w", err)
		}
		s.dev = dev
	}
	isNew := s.dev == nil
	if isNew {
		s.dev = s.cont.NewDevice()
	}
	s.cli.SetDevice(s.dev)
	if !isNew {
		return nil
	}
	s.log.Info().Msg("registering a new encrypted-chat device")
	if err := s.cli.RegisterE2EE(ctx, s.Saved.UserID); err != nil {
		s.dev = nil
		return fmt.Errorf("register e2ee device: %w", err)
	}
	if stale, err := s.cont.GetDevice(ctx, *s.dev.ID); err == nil && stale != nil {
		if err = s.cont.DeleteDevice(ctx, stale); err != nil {
			return err
		}
	}
	if err := s.dev.Save(ctx); err != nil {
		return err
	}
	// session.json is written by Save once the caller's flow succeeded: a failed login must leave none behind.
	s.Saved.DeviceID = s.dev.ID.Device
	return nil
}

// Save persists the cookies and, if the LightSpeed socket synced, the reusable state.
func (s *Session) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, err := s.cli.DumpState(); err == nil && st != nil {
		s.Saved.State = st
	}
	vals := s.cli.GetCookies().GetAll()
	for k, v := range vals {
		s.Saved.Cookies[string(k)] = v
	}
	return s.Saved.write(s.dir)
}

// Close saves the state and drops both sockets.
func (s *Session) Close() {
	s.stopBackground()
	_ = s.Save()
	if s.wa != nil {
		s.wa.Disconnect()
	}
	s.cli.Disconnect()
	_ = s.cont.Close()
}

// Discard drops both sockets without writing session.json.
func (s *Session) Discard() { s.discard() }

// discard drops both sockets without writing session.json.
func (s *Session) discard() {
	s.stopBackground()
	if s.wa != nil {
		s.wa.Disconnect()
	}
	s.cli.Disconnect()
	_ = s.cont.Close()
}

// Err delivers the first permanent transport error (nil channel value never sent).
func (s *Session) Err() <-chan error { return s.permanent }

// LastActivity is when a LightSpeed table or E2EE event last arrived.
func (s *Session) LastActivity() time.Time { return s.lastTable.Get() }

// Connected reports which transports are up.
// EverConnected says whether a socket was ever up in this run: until then no send can have left.
func (s *Session) EverConnected() bool {
	select {
	case <-s.lsReady:
		return true
	case <-s.waReady:
		return true
	default:
		return false
	}
}

func (s *Session) Connected() (ls, e2ee bool) {
	return s.cli.IsConnected(), s.wa != nil && s.wa.IsConnected()
}

func (s *Session) onLS(ctx context.Context, raw any) {
	switch evt := raw.(type) {
	case *table.LSTable:
		s.lastTable.Set(time.Now())
		s.handleTable(evt)
		s.cli.PostHandlePublishResponse(evt)
	case *messagix.ConnectedEvent, *messagix.ReconnectedEvent:
		s.lsOnce.Do(func() { close(s.lsReady) })
	case *messagix.PermanentErrorEvent:
		s.giveUp(evt.Err)
	case *messagix.TransientDisconnectEvent:
		// messagix retries forever; a block or a run of failures must stop the program instead (and start the cooldown).
		if Blocked(evt.Err) || LoggedOut(evt.Err) || evt.ConnectionAttempts >= maxReconnects {
			s.giveUp(evt.Err)
			return
		}
		s.log.Warn().Err(evt.Err).Msg("LightSpeed socket dropped, reconnecting")
	}
}

// maxReconnects is how many failed reconnects in a row either socket gets before msgr gives up.
const maxReconnects = 5

// giveUp reports the first permanent transport error; whoever holds the session then closes both sockets.
func (s *Session) giveUp(err error) {
	if err == nil {
		err = errors.New("socket closed")
	}
	select {
	case s.permanent <- err:
	default:
	}
}

// mayReconnect is whatsmeow's AutoReconnectHook: false stops the retry loop.
func (s *Session) mayReconnect(err error, failures int) bool {
	if until, _ := pace.Active(s.DB); !until.IsZero() || Blocked(err) || LoggedOut(err) || failures >= maxReconnects {
		s.giveUp(err)
		return false
	}
	return true
}

func (s *Session) onE2EE(raw any) bool {
	switch evt := raw.(type) {
	case *events.Connected:
		s.waOnce.Do(func() { close(s.waReady) })
	case *events.FBMessage:
		s.lastTable.Set(time.Now())
		return s.handleFB(evt)
	case *events.JoinedGroup: // added to an encrypted group: its name only arrives here
		_ = s.DB.UpsertChat(mstore.Chat{ID: evt.JID.User, JID: evt.JID.String(), Kind: "group", E2EE: true, Name: evt.Name, LastTS: time.Now().UnixMilli()})
	case *events.UndecryptableMessage:
		s.lastTable.Set(time.Now())
		s.handleUndecryptable(evt)
	case *events.CATRefreshError:
		s.giveUp(fmt.Errorf("refresh crypto auth token: %w", evt.Error))
	case *events.LoggedOut:
		s.giveUp(messagix.ErrICDCUnauthorized)
	case *events.TemporaryBan:
		s.giveUp(fmt.Errorf("%w: %s", ErrBanned, evt))
	case *events.ConnectFailure:
		s.giveUp(fmt.Errorf("%w: connect failure %d %s", ErrBanned, evt.Reason, evt.Message))
	case *events.ClientOutdated:
		s.giveUp(errors.New("Meta says this client is outdated: update msgr"))
	case *events.StreamReplaced:
		s.giveUp(errors.New("another client took over the encrypted-chat device (stream replaced)"))
	case *events.StreamError:
		s.giveUp(fmt.Errorf("encrypted-chat stream error %s", evt.Code))
	}
	return true
}

// nameIfUnknown asks Meta once per process for the name of a person who is not in the contacts yet: a first message from
// someone who is not a friend arrives with no name, and sync never delivers one. Needs the LightSpeed socket (it is a LightSpeed task).
// The ask waits in the background line, so a burst of strangers is paced and capped instead of one request each at once.
func (s *Session) nameIfUnknown(id string) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || s.DB.ContactName(id) != "" {
		return
	}
	if ls, _ := s.Connected(); !ls {
		return
	}
	if _, seen := s.asked.LoadOrStore(id, true); seen {
		return
	}
	if !s.background(func(ctx context.Context) {
		if resp, err := s.cli.ExecuteTasks(ctx, &socket.GetContactsFullTask{ContactID: n}); err == nil {
			s.handleTable(resp)
		} else {
			s.log.Debug().Err(err).Str("id", id).Msg("contact lookup failed")
		}
	}) {
		s.asked.Delete(id) // dropped: asked again when this person writes next
	}
}
