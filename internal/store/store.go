// Package store is messages.db: chats, messages (with FTS5), contacts, reactions and small app state.
// Build with -tags sqlite_fts5.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// DB is the opened messages.db.
type DB struct{ *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS chats(
  id TEXT PRIMARY KEY,
  jid TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT 'dm',
  e2ee INTEGER NOT NULL DEFAULT 0,
  thread_key INTEGER NOT NULL DEFAULT 0,
  name TEXT NOT NULL DEFAULT '',
  last_ts INTEGER NOT NULL DEFAULT 0,
  last_read_ts INTEGER NOT NULL DEFAULT 0,
  snippet TEXT NOT NULL DEFAULT '',
  request INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS messages(
  chat_id TEXT NOT NULL,
  msg_id TEXT NOT NULL,
  sender_id TEXT NOT NULL DEFAULT '',
  ts INTEGER NOT NULL,
  from_me INTEGER NOT NULL DEFAULT 0,
  kind TEXT NOT NULL DEFAULT 'text',
  body TEXT NOT NULL DEFAULT '',
  media_json TEXT NOT NULL DEFAULT '',
  reply_to TEXT NOT NULL DEFAULT '',
  transport TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(chat_id, msg_id)
);
CREATE INDEX IF NOT EXISTS messages_chat_ts ON messages(chat_id, ts);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(body, content='messages', content_rowid='rowid');
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
  INSERT INTO messages_fts(rowid, body) VALUES (new.rowid, new.body);
END;
CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, body) VALUES ('delete', old.rowid, old.body);
END;
CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, body) VALUES ('delete', old.rowid, old.body);
  INSERT INTO messages_fts(rowid, body) VALUES (new.rowid, new.body);
END;
CREATE TABLE IF NOT EXISTS contacts(
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL DEFAULT '',
  username TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS reactions(
  chat_id TEXT NOT NULL, msg_id TEXT NOT NULL, sender_id TEXT NOT NULL, emoji TEXT NOT NULL, ts INTEGER NOT NULL,
  PRIMARY KEY(chat_id, msg_id, sender_id)
);
CREATE TABLE IF NOT EXISTS app_state(key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS members(chat_id TEXT NOT NULL, user_id TEXT NOT NULL, admin INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(chat_id, user_id));
`

// Open creates dir and messages.db (0700/0600) and migrates it.
func Open(dir string) (*DB, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "messages.db")
	if err := Private(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=10000&_journal_mode=WAL&_foreign_keys=on")
	if err != nil {
		return nil, err
	}
	if _, err = db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate messages.db (build with -tags sqlite_fts5): %w", err)
	}
	// stores from before 0.1.7 lack chats.request, from before 0.2.0 chats.muted_until (unix ms, -1 = until unmuted, 0 = not muted)
	for _, col := range []string{"request", "muted_until"} {
		var has int
		if err = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('chats') WHERE name=?`, col).Scan(&has); err == nil && has == 0 {
			_, err = db.Exec(`ALTER TABLE chats ADD COLUMN ` + col + ` INTEGER NOT NULL DEFAULT 0`)
			if err != nil && strings.Contains(err.Error(), "duplicate column") { // another msgr process migrated first
				err = nil
			}
		}
		if err != nil {
			break
		}
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate messages.db: %w", err)
	}
	for _, sfx := range []string{"-wal", "-shm"} { // SQLite creates these after the main file, so tighten them too
		_ = os.Chmod(path+sfx, 0o600)
	}
	return &DB{db}, nil
}

// Private creates path empty with mode 0600 when missing, so SQLite (which copies the mode to -wal/-shm) never makes it wider.
func Private(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// Chat is one conversation. ID is the other person's id (DM) or the group id.
type Chat struct {
	ID, JID, Kind, Name, Snippet string
	E2EE                         bool
	ThreadKey                    int64
	LastTS, LastReadTS           int64 // unix ms
	Unread                       int
	Request                      bool  // a message request: Meta holds its encrypted messages until it is accepted
	MutedUntil                   int64 // unix ms; -1 until unmuted; 0 not muted
}

// Message is one stored message; TS is unix ms.
type Message struct {
	ChatID, ID, SenderID, Kind, Body, MediaJSON, ReplyTo, Transport string
	TS                                                              int64
	FromMe                                                          bool
	Reactions                                                       string
}

// Contact is a person the account has seen.
type Contact struct{ ID, Name, Username string }

// UpsertChat merges: empty fields (kind included) keep the stored value, last_ts only moves forward.
func (d *DB) UpsertChat(c Chat) error {
	_, err := d.Exec(`INSERT INTO chats(id,jid,kind,e2ee,thread_key,name,last_ts,last_read_ts,snippet) VALUES(?,?,COALESCE(NULLIF(?3,''),'dm'),?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET
 jid=CASE WHEN excluded.jid<>'' THEN excluded.jid ELSE jid END,
 kind=CASE WHEN kind='marketplace' THEN kind WHEN ?3<>'' THEN ?3 ELSE kind END, -- Meta follows a Marketplace thread with plain group events
 e2ee=MAX(e2ee,excluded.e2ee),
 thread_key=CASE WHEN excluded.thread_key<>0 THEN excluded.thread_key ELSE thread_key END,
 name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE name END,
 last_read_ts=MAX(last_read_ts,excluded.last_read_ts),
 snippet=CASE WHEN excluded.last_ts>=last_ts AND excluded.snippet<>'' THEN excluded.snippet ELSE snippet END,
 last_ts=MAX(last_ts,excluded.last_ts)`,
		c.ID, c.JID, c.Kind, b2i(c.E2EE), c.ThreadKey, c.Name, c.LastTS, c.LastReadTS, c.Snippet)
	return err
}

// GetChat reads one chat by exact id.
func (d *DB) GetChat(id string) (Chat, error) {
	return scanChat(d.QueryRow(`SELECT `+chatCols+` FROM chats c WHERE c.id=?`, id))
}

// SetRequest marks a chat as a message request (or, once accepted, not). UpsertChat leaves the flag alone.
func (d *DB) SetRequest(chat string, request bool) error {
	_, err := d.Exec(`UPDATE chats SET request=? WHERE id=?`, b2i(request), chat)
	return err
}

// UpsertMessage stores a message and bumps its chat. A later row replaces an earlier one with the same id.
func (d *DB) UpsertMessage(m Message) error {
	_, err := d.Exec(`INSERT INTO messages(chat_id,msg_id,sender_id,ts,from_me,kind,body,media_json,reply_to,transport) VALUES(?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(chat_id,msg_id) DO UPDATE SET
 sender_id=CASE WHEN excluded.sender_id<>'' THEN excluded.sender_id ELSE sender_id END,
 ts=excluded.ts, from_me=MAX(from_me,excluded.from_me), kind=CASE WHEN ?6<>'' THEN ?6 ELSE kind END,
 body=excluded.body, media_json=CASE WHEN excluded.media_json<>'' THEN excluded.media_json ELSE media_json END,
 reply_to=excluded.reply_to, transport=excluded.transport`,
		m.ChatID, m.ID, m.SenderID, m.TS, b2i(m.FromMe), m.Kind, m.Body, m.MediaJSON, m.ReplyTo, m.Transport)
	if err != nil {
		return err
	}
	snip := m.Body
	if snip == "" {
		snip = "[" + m.Kind + "]"
	}
	return d.UpsertChat(Chat{ID: m.ChatID, LastTS: m.TS, Snippet: snip})
}

// dropSnippet empties the chat's preview when it shows this message; chatCols then falls back to the newest stored one.
const dropSnippet = `UPDATE chats SET snippet='' WHERE id=?1 AND snippet=(SELECT CASE WHEN body='' THEN '['||kind||']' ELSE body END FROM messages WHERE chat_id=?1 AND msg_id=?2)`

// DeleteMessage removes an unsent message.
func (d *DB) DeleteMessage(chat, id string) error {
	if _, err := d.Exec(dropSnippet, chat, id); err != nil {
		return err
	}
	_, err := d.Exec(`DELETE FROM messages WHERE chat_id=? AND msg_id=?`, chat, id)
	return err
}

// SetReaction stores or (empty emoji) removes one reaction.
func (d *DB) SetReaction(chat, msg, sender, emoji string, ts int64) error {
	if emoji == "" {
		_, err := d.Exec(`DELETE FROM reactions WHERE chat_id=? AND msg_id=? AND sender_id=?`, chat, msg, sender)
		return err
	}
	_, err := d.Exec(`INSERT INTO reactions VALUES(?,?,?,?,?) ON CONFLICT DO UPDATE SET emoji=excluded.emoji, ts=excluded.ts`, chat, msg, sender, emoji, ts)
	return err
}

// UpsertContact keeps the best known name.
func (d *DB) UpsertContact(c Contact) error {
	_, err := d.Exec(`INSERT INTO contacts VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET
 name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE name END,
 username=CASE WHEN excluded.username<>'' THEN excluded.username ELSE username END`, c.ID, c.Name, c.Username)
	return err
}

// ContactName returns the stored name for an id ("" when unknown).
func (d *DB) ContactName(id string) string {
	var n string
	_ = d.QueryRow(`SELECT name FROM contacts WHERE id=?`, id).Scan(&n)
	return n
}

// SearchContacts matches name, username or id; like ListChats, a limit of 0 means all.
func (d *DB) SearchContacts(q string, limit int) ([]Contact, error) {
	if limit <= 0 {
		limit = -1 // SQLite's "no limit": LIMIT 0 would hide every match
	}
	rows, err := d.Query(`SELECT id,name,username FROM contacts WHERE name LIKE ? ESCAPE '\' OR username LIKE ? ESCAPE '\' OR id=? ORDER BY name LIMIT ?`,
		like(q), like(q), q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Contact
	for rows.Next() {
		var c Contact
		if err := rows.Scan(&c.ID, &c.Name, &c.Username); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const chatCols = `c.id,c.jid,c.kind,c.e2ee,c.thread_key,
 COALESCE(NULLIF(c.name,''),(SELECT name FROM contacts WHERE id=c.id),''),
 c.last_ts,c.last_read_ts,
 COALESCE(NULLIF(c.snippet,''),(SELECT CASE WHEN m.body='' THEN '['||m.kind||']' ELSE m.body END FROM messages m WHERE m.chat_id=c.id ORDER BY m.ts DESC LIMIT 1),''),
 (SELECT COUNT(*) FROM messages m WHERE m.chat_id=c.id AND m.from_me=0 AND m.ts>MAX(c.last_read_ts,COALESCE((SELECT MAX(ts) FROM messages o WHERE o.chat_id=c.id AND o.from_me=1),0))),
 c.request,c.muted_until`

func scanChat(r interface{ Scan(...any) error }) (Chat, error) {
	var c Chat
	var e, req int
	err := r.Scan(&c.ID, &c.JID, &c.Kind, &e, &c.ThreadKey, &c.Name, &c.LastTS, &c.LastReadTS, &c.Snippet, &c.Unread, &req, &c.MutedUntil)
	c.E2EE, c.Request = e != 0, req != 0
	return c, err
}

// ListChats returns chats newest first; unread keeps only chats with unread messages, requests only message requests.
func (d *DB) ListChats(query string, unread, requests bool, limit int) ([]Chat, error) {
	rows, err := d.Query(`SELECT `+chatCols+` FROM chats c WHERE (?='' OR c.name LIKE ? ESCAPE '\' OR c.id=? OR EXISTS(SELECT 1 FROM contacts k WHERE k.id=c.id AND k.name LIKE ? ESCAPE '\')) ORDER BY c.last_ts DESC`,
		query, like(query), query, like(query))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Chat
	for rows.Next() {
		c, err := scanChat(rows)
		if err != nil {
			return nil, err
		}
		if (unread && c.Unread == 0) || (requests && !c.Request) {
			continue
		}
		out = append(out, c)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// ErrAmbiguous is returned by ResolveChat when a name matches several chats.
var ErrAmbiguous = errors.New("ambiguous chat")

// ResolveChat finds one chat by id or jid, exact name, or (unless exact) name fragment; pick (1-based) chooses among several.
// An empty query matches nothing. Sends use exact so a typo or a fragment never picks the recipient.
func (d *DB) ResolveChat(q string, pick int, exact bool) (Chat, []Chat, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return Chat{}, nil, sql.ErrNoRows
	}
	const name = `COALESCE(NULLIF(c.name,''),(SELECT name FROM contacts WHERE id=c.id),'')`
	passes := []struct {
		where string
		arg   []any
	}{
		{`c.id=? OR c.jid=?`, []any{q, q}},
		{`LOWER(` + name + `)=LOWER(?)`, []any{q}},
		{name + ` LIKE ? ESCAPE '\'`, []any{like(q)}},
	}
	if exact {
		passes = passes[:2]
	}
	for _, p := range passes {
		rows, err := d.Query(`SELECT `+chatCols+` FROM chats c WHERE `+p.where+` ORDER BY c.last_ts DESC`, p.arg...)
		if err != nil {
			return Chat{}, nil, err
		}
		var found []Chat
		for rows.Next() {
			c, err := scanChat(rows)
			if err != nil {
				rows.Close()
				return Chat{}, nil, err
			}
			found = append(found, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Chat{}, nil, err
		}
		switch {
		case len(found) == 1:
			return found[0], nil, nil
		case len(found) > 1 && pick >= 1 && pick <= len(found):
			return found[pick-1], nil, nil
		case len(found) > 1:
			return Chat{}, found, ErrAmbiguous
		}
	}
	return Chat{}, nil, sql.ErrNoRows
}

// MessageFilter narrows ListMessages and Search.
type MessageFilter struct {
	Chat             string
	After, Before    int64 // unix ms, 0 = open
	FromMe, FromThem bool
	Limit            int
	Asc              bool
}

func (f MessageFilter) where() (string, []any) {
	w, a := []string{"1=1"}, []any{}
	if f.Chat != "" {
		w, a = append(w, "m.chat_id=?"), append(a, f.Chat)
	}
	if f.After > 0 {
		w, a = append(w, "m.ts>?"), append(a, f.After)
	}
	if f.Before > 0 {
		w, a = append(w, "m.ts<?"), append(a, f.Before)
	}
	if f.FromMe {
		w = append(w, "m.from_me=1")
	}
	if f.FromThem {
		w = append(w, "m.from_me=0")
	}
	return strings.Join(w, " AND "), a
}

const msgCols = `m.chat_id,m.msg_id,m.sender_id,m.ts,m.from_me,m.kind,m.body,m.media_json,m.reply_to,m.transport,
 COALESCE((SELECT group_concat(emoji,'') FROM reactions r WHERE r.chat_id=m.chat_id AND r.msg_id=m.msg_id),'')`

func scanMsgs(rows *sql.Rows, err error) ([]Message, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var fm int
		if err := rows.Scan(&m.ChatID, &m.ID, &m.SenderID, &m.TS, &fm, &m.Kind, &m.Body, &m.MediaJSON, &m.ReplyTo, &m.Transport, &m.Reactions); err != nil {
			return nil, err
		}
		m.FromMe = fm != 0
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListMessages returns messages newest first (oldest first with Asc).
func (d *DB) ListMessages(f MessageFilter) ([]Message, error) {
	w, a := f.where()
	order := "DESC"
	if f.Asc {
		order = "ASC"
	}
	if f.Limit <= 0 {
		f.Limit = 50
	}
	return scanMsgs(d.Query(`SELECT `+msgCols+` FROM messages m WHERE `+w+` ORDER BY m.ts `+order+` LIMIT ?`, append(a, f.Limit)...))
}

// SearchMessages runs an FTS5 query. Plain words are quoted so punctuation cannot break the syntax.
func (d *DB) SearchMessages(q string, f MessageFilter) ([]Message, error) {
	w, a := f.where()
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if strings.TrimSpace(q) == "" {
		return nil, nil
	}
	return scanMsgs(d.Query(`SELECT `+msgCols+` FROM messages_fts JOIN messages m ON m.rowid=messages_fts.rowid WHERE messages_fts MATCH ? AND `+w+` ORDER BY m.ts DESC LIMIT ?`,
		append([]any{ftsQuote(q)}, append(a, f.Limit)...)...))
}

// GetMessage finds a message by id, optionally inside one chat.
func (d *DB) GetMessage(id, chat string) (Message, error) {
	ms, err := scanMsgs(d.Query(`SELECT `+msgCols+` FROM messages m WHERE m.msg_id=? AND (?='' OR m.chat_id=?) LIMIT 1`, id, chat, chat))
	if err != nil {
		return Message{}, err
	}
	if len(ms) == 0 {
		return Message{}, sql.ErrNoRows
	}
	return ms[0], nil
}

// StateLastSync is the app_state key `sync` refreshes (unix ms): reads are offline, so their age is what the reader needs to know.
const StateLastSync = "last_sync_ms"

// State reads one app_state value ("" if unset or unreadable: where that difference matters, use ReadState).
func (d *DB) State(key string) string {
	v, _ := d.ReadState(key)
	return v
}

// ReadState reads one app_state value ("" if unset).
func (d *DB) ReadState(key string) (string, error) {
	var v string
	err := d.QueryRow(`SELECT value FROM app_state WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetState writes one app_state value.
func (d *DB) SetState(key, val string) error {
	_, err := d.Exec(`INSERT INTO app_state VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, val)
	return err
}

// StateTime reads a unix-ms app_state value as a time (zero if unset).
func (d *DB) StateTime(key string) time.Time {
	ms, _ := strconv.ParseInt(d.State(key), 10, 64)
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func like(q string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q) + "%"
}

func ftsQuote(q string) string {
	words := strings.Fields(q)
	for i, w := range words {
		words[i] = `"` + strings.ReplaceAll(w, `"`, `""`) + `"`
	}
	return strings.Join(words, " ")
}

// UpdateBody rewrites a stored message body (an edit).
func (d *DB) UpdateBody(chat, id, body string) error {
	if _, err := d.Exec(dropSnippet, chat, id); err != nil {
		return err
	}
	_, err := d.Exec(`UPDATE messages SET body=? WHERE chat_id=? AND msg_id=?`, body, chat, id)
	return err
}

// SetMuted records a chat's mute state (unix ms; -1 until unmuted; 0 not muted).
func (d *DB) SetMuted(chat string, until int64) error {
	_, err := d.Exec(`UPDATE chats SET muted_until=? WHERE id=?`, until, chat)
	return err
}

// DeleteChat forgets a chat and everything stored under it (Messenger's "delete chat" takes the thread away from this account).
func (d *DB) DeleteChat(chat string) error {
	for _, q := range []string{`DELETE FROM messages WHERE chat_id=?`, `DELETE FROM reactions WHERE chat_id=?`, `DELETE FROM members WHERE chat_id=?`, `DELETE FROM chats WHERE id=?`} {
		if _, err := d.Exec(q, chat); err != nil {
			return err
		}
	}
	return nil
}

// Member is one participant of a group.
type Member struct {
	ID, Name string
	Admin    bool
}

// SetMember records (or, with remove, forgets) a group participant.
func (d *DB) SetMember(chat, user string, admin, remove bool) error {
	if remove {
		_, err := d.Exec(`DELETE FROM members WHERE chat_id=? AND user_id=?`, chat, user)
		return err
	}
	_, err := d.Exec(`INSERT INTO members VALUES(?,?,?) ON CONFLICT DO UPDATE SET admin=excluded.admin`, chat, user, b2i(admin))
	return err
}

// ReplaceMembers swaps a group's whole participant list (a live read of an encrypted group).
func (d *DB) ReplaceMembers(chat string, ms []Member) error {
	if _, err := d.Exec(`DELETE FROM members WHERE chat_id=?`, chat); err != nil {
		return err
	}
	for _, m := range ms {
		if err := d.SetMember(chat, m.ID, m.Admin, false); err != nil {
			return err
		}
	}
	return nil
}

// Members lists a group's participants with their names (admins first).
func (d *DB) Members(chat string) ([]Member, error) {
	rows, err := d.Query(`SELECT m.user_id, COALESCE((SELECT name FROM contacts WHERE id=m.user_id),''), m.admin FROM members m WHERE m.chat_id=? ORDER BY m.admin DESC, m.user_id`, chat)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		var m Member
		var a int
		if err := rows.Scan(&m.ID, &m.Name, &a); err != nil {
			return nil, err
		}
		m.Admin = a != 0
		out = append(out, m)
	}
	return out, rows.Err()
}

// MapThread remembers which chat a LightSpeed thread key belongs to (hybrid threads move to a JID id).
func (d *DB) MapThread(key int64, chat string) error {
	return d.SetState("tk:"+strconv.FormatInt(key, 10), chat)
}

// ChatForThread returns the chat id of a thread key (the key itself unless mapped).
func (d *DB) ChatForThread(key int64) string {
	if c := d.State("tk:" + strconv.FormatInt(key, 10)); c != "" {
		return c
	}
	return strconv.FormatInt(key, 10)
}
