package meta

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	armadillo "go.mau.fi/whatsmeow/proto"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMediaTransport"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/dgw"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/methods"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
	"go.mau.fi/mautrix-meta/pkg/messagix/useragent"

	"github.com/mihailmariusiondev/msgr/internal/store"
)

// Sent is the result of a send.
type Sent struct {
	ID string    `json:"id"`
	TS time.Time `json:"ts"`
}

// ErrUnconfirmed means the request was written but no acknowledgement arrived: do not blindly retry.
var ErrUnconfirmed = errors.New("sent but not confirmed by the server")

// webStanzaIDPlatformBits is how the web client marks its stanza ids (mautrix-meta connector/handlematrix.go).
const webStanzaIDPlatformBits = 0x1f << 17

func newStanzaID() string {
	return strconv.FormatInt(methods.GenerateEpochID()&^webStanzaIDPlatformBits, 10)
}

// ChatJID is the E2EE address of a chat.
func ChatJID(c store.Chat) waTypes.JID {
	if c.JID != "" {
		if j, err := waTypes.ParseJID(c.JID); err == nil {
			return j
		}
	}
	srv := waTypes.MessengerServer
	if c.Kind == "group" {
		srv = waTypes.GroupServer
	}
	return waTypes.JID{User: c.ID, Server: srv}
}

func consumer(c *waConsumerApplication.ConsumerApplication_Content) *waConsumerApplication.ConsumerApplication {
	return &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
		Payload: &waConsumerApplication.ConsumerApplication_Payload_Content{Content: c}}}
}

// Quoted finds the stored message a reply points at. Replies need it (the wire format names the quoted sender) and are
// only wired for encrypted chats.
func Quoted(db *store.DB, chat store.Chat, replyTo string) (store.Message, error) {
	if !chat.E2EE {
		return store.Message{}, errors.New("--reply-to is not supported for non-encrypted chats yet")
	}
	m, err := db.GetMessage(replyTo, chat.ID)
	if err != nil {
		return m, fmt.Errorf("message %s to reply to is not in the local store (run `msgr sync --once`): %w", replyTo, sql.ErrNoRows)
	}
	return m, nil
}

func (s *Session) replyMeta(chat store.Chat, replyTo string) (*waMsgApplication.MessageApplication_Metadata, error) {
	meta := &waMsgApplication.MessageApplication_Metadata{}
	if replyTo != "" {
		q, err := Quoted(s.DB, chat, replyTo)
		if err != nil {
			return nil, err
		}
		sender := q.SenderID
		if q.FromMe || sender == "" {
			sender = s.SelfID()
		}
		meta.QuotedMessage = &waMsgApplication.MessageApplication_Metadata_QuotedMessage{
			StanzaID: proto.String(replyTo), Participant: proto.String(waTypes.JID{User: sender, Server: waTypes.MessengerServer}.String())}
	}
	return meta, nil
}

func (s *Session) sendE2EE(ctx context.Context, chat store.Chat, msg armadillo.RealMessageApplicationSub, meta *waMsgApplication.MessageApplication_Metadata) (Sent, error) {
	if err := s.ConnectE2EE(ctx); err != nil {
		return Sent{}, err
	}
	id := newStanzaID()
	undo := s.wire()
	resp, err := s.sendFB(ctx, ChatJID(chat), msg, meta, whatsmeow.SendRequestExtra{ID: id})
	var iq *whatsmeow.IQError
	if errors.As(err, &iq) { // whatever its code: only the group and device lookups ask an IQ, and both come before the message (a refused message is ErrServerReturnedError)
		undo()
		return Sent{}, fmt.Errorf("nothing was sent, the lookup before it failed: %w", err)
	}
	if err != nil { // otherwise whatsmeow does not say whether the message had left
		return Sent{}, s.waErr(err, undo)
	}
	return Sent{ID: id, TS: resp.Timestamp}, nil
}

// CreateGroup makes an end-to-end encrypted group (Meta's Armadillo groups, the g.us server of the E2EE socket) and stores it.
// Meta's web client only creates plain groups, so this is the one route to an encrypted group. The creator is added implicitly.
func (s *Session) CreateGroup(ctx context.Context, name string, members []string) (store.Chat, error) {
	if err := s.ConnectE2EE(ctx); err != nil {
		return store.Chat{}, err
	}
	jids := make([]waTypes.JID, len(members))
	for i, m := range members {
		jids[i] = waTypes.JID{User: m, Server: waTypes.MessengerServer}
	}
	undo := s.wire()
	info, err := s.wa.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: name, Participants: jids})
	if err != nil {
		return store.Chat{}, s.waErr(err, undo) // unless refused the group may exist: look before creating another
	}
	c := store.Chat{ID: info.JID.User, JID: info.JID.String(), Kind: "group", E2EE: true, Name: name, LastTS: time.Now().UnixMilli()}
	return c, s.DB.UpsertChat(c)
}

// SendText sends a text message, encrypted when the chat is (the default for any new personal chat).
func (s *Session) SendText(ctx context.Context, chat store.Chat, text, replyTo string) (Sent, error) {
	var sent Sent
	rm, err := s.replyMeta(chat, replyTo)
	if err != nil {
		return Sent{}, err
	}
	if chat.E2EE {
		sent, err = s.sendE2EE(ctx, chat, consumer(&waConsumerApplication.ConsumerApplication_Content{
			Content: &waConsumerApplication.ConsumerApplication_Content_MessageText{MessageText: &waCommon.MessageText{Text: &text}}}), rm)
	} else {
		sent, err = s.sendLS(ctx, chat, text)
	}
	if err != nil {
		return Sent{}, err
	}
	s.recordSent(chat, sent, "text", text, "", replyTo)
	return sent, nil
}

// sendLS sends text through the LightSpeed socket (non-encrypted chats). shortcut: replies to a message (refused by Quoted) are not wired for plain chats.
func (s *Session) sendLS(ctx context.Context, chat store.Chat, text string) (Sent, error) {
	if err := s.needThread(ctx, chat); err != nil {
		return Sent{}, err
	}
	if err := s.cli.WaitUntilCanSendMessages(ctx, 15*time.Second); err != nil {
		return Sent{}, err
	}
	return s.sendTask(ctx, &socket.SendMessageTask{
		ThreadId: chat.ThreadKey, Otid: methods.GenerateEpochID(), Source: table.MESSENGER_INBOX_IN_THREAD, InitiatingSource: table.FACEBOOK_INBOX,
		SendType: table.TEXT, SyncGroup: 1, Text: text,
	})
}

// sendTask runs one SendMessageTask and waits for the message id Meta assigns to its otid.
func (s *Session) sendTask(ctx context.Context, task *socket.SendMessageTask) (Sent, error) {
	undo := s.wire()
	resp, err := s.exec(ctx, task)
	if err != nil {
		return Sent{}, fmt.Errorf("%w: %w", ErrUnconfirmed, err)
	}
	want := strconv.FormatInt(task.Otid, 10)
	if resp != nil {
		for _, r := range resp.LSReplaceOptimsiticMessage {
			if r.OfflineThreadingId == want {
				return Sent{ID: r.MessageId, TS: time.Now()}, nil
			}
		}
		for _, f := range resp.LSMarkOptimisticMessageFailed { // the one row that names this message and says it failed
			if f.OTID == want {
				undo()
				return Sent{}, fmt.Errorf("server rejected the message: %s", f.Message)
			}
		}
	}
	return Sent{}, fmt.Errorf("%w: no message id in the response", ErrUnconfirmed)
}

func (s *Session) recordSent(chat store.Chat, sent Sent, kind, body, media, replyTo string) {
	if chat.Kind == "dm" {
		s.nameIfUnknown(chat.ID)
	}
	tr := "ls"
	if chat.E2EE {
		tr = "e2ee"
	}
	s.stored(s.DB.UpsertMessage(store.Message{ChatID: chat.ID, ID: sent.ID, SenderID: s.SelfID(), TS: sent.TS.UnixMilli(), FromMe: true, Kind: kind, Body: body, MediaJSON: media, ReplyTo: replyTo, Transport: tr}))
	s.stored(s.DB.UpsertChat(store.Chat{ID: chat.ID, JID: chat.JID, Kind: chat.Kind, E2EE: chat.E2EE, ThreadKey: chat.ThreadKey}))
}

// SendReaction reacts to a message (or, with empty emoji, takes the reaction back).
func (s *Session) SendReaction(ctx context.Context, chat store.Chat, target store.Message, emoji string) (Sent, error) {
	if !chat.E2EE {
		return s.reactLS(ctx, chat, target, emoji)
	}
	key := waKey(chat, target)
	sent, err := s.sendE2EE(ctx, chat, consumer(&waConsumerApplication.ConsumerApplication_Content{
		Content: &waConsumerApplication.ConsumerApplication_Content_ReactionMessage{ReactionMessage: &waConsumerApplication.ConsumerApplication_ReactionMessage{
			Key: key, Text: proto.String(emoji), SenderTimestampMS: proto.Int64(time.Now().UnixMilli())}}}), nil)
	if err == nil {
		s.stored(s.DB.SetReaction(chat.ID, target.ID, s.SelfID(), emoji, sent.TS.UnixMilli()))
	}
	return sent, err
}

func (s *Session) reactLS(ctx context.Context, chat store.Chat, target store.Message, emoji string) (Sent, error) {
	if err := s.needThread(ctx, chat); err != nil {
		return Sent{}, err
	}
	if _, err := s.lsTask(ctx, &socket.SendReactionTask{
		ThreadKey: chat.ThreadKey, TimestampMs: time.Now().UnixMilli(), MessageID: target.ID, ActorID: s.Saved.UserID,
		Reaction: emoji, SyncGroup: 1, SendAttribution: table.MESSENGER_INBOX_IN_THREAD,
	}); err != nil {
		return Sent{}, err
	}
	s.stored(s.DB.SetReaction(chat.ID, target.ID, s.SelfID(), emoji, time.Now().UnixMilli()))
	return Sent{ID: target.ID, TS: time.Now()}, nil
}

var mediaTypes = map[string]whatsmeow.MediaType{"image": whatsmeow.MediaImage, "video": whatsmeow.MediaVideo, "audio": whatsmeow.MediaAudio, "document": whatsmeow.MediaDocument}

// CheckFile refuses a file send that cannot work, before any pacing wait or upload.
func CheckFile(chat store.Chat, path, as string) error {
	if _, ok := mediaTypes[as]; as != "" && as != "auto" && !ok {
		return fmt.Errorf("unknown --as %q (auto|document|audio|image|video)", as)
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return fmt.Errorf("%s is a directory", path)
	}
	if !chat.E2EE && as != "" && as != "auto" { // the web upload takes its kind from the file's type
		return fmt.Errorf("--as works in encrypted chats only; drop it to send this file")
	}
	return nil
}

// audioExt covers the audio files http.DetectContentType cannot tell from a document (m4a is octet-stream, ogg is application/ogg).
var audioExt = map[string]string{".m4a": "audio/mp4", ".mp3": "audio/mpeg", ".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg", ".wav": "audio/wav", ".aac": "audio/aac", ".flac": "audio/flac"}

func detectMime(path string, data []byte) string {
	mime := http.DetectContentType(data)
	if a, ok := audioExt[strings.ToLower(filepath.Ext(path))]; ok && !strings.HasPrefix(mime, "audio/") {
		return a
	}
	return mime
}

// kindOf is the attachment kind of a mime type.
func kindOf(mime string) string {
	for _, kind := range []string{"image", "video", "audio"} {
		if strings.HasPrefix(mime, kind) {
			return kind
		}
	}
	return "document"
}

// SendFile uploads and sends one file, checked by CheckFile before. In an encrypted chat the kind follows the mime type unless forced.
func (s *Session) SendFile(ctx context.Context, chat store.Chat, path, caption, name, mime, as, replyTo string) (Sent, error) {
	rm, err := s.replyMeta(chat, replyTo)
	if err != nil {
		return Sent{}, err
	}
	if !chat.E2EE {
		sent, kind, err := s.sendFileLS(ctx, chat, path, caption, name, mime)
		if err == nil {
			s.recordSent(chat, sent, kind, caption, "", replyTo)
		}
		return sent, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Sent{}, err
	}
	if mime == "" {
		mime = detectMime(path, data)
	}
	if name == "" {
		name = filepath.Base(path)
	}
	kind := as
	if kind == "" || kind == "auto" {
		kind = kindOf(mime)
		if mime == "image/gif" {
			kind = "document"
		}
	}
	mt := mediaTypes[kind]
	if caption != "" && (kind == "document" || kind == "audio") { // the protocol has no caption field there: it would be dropped silently
		return Sent{}, fmt.Errorf("a caption works on images and videos only, not on a %s", kind)
	}
	if err := s.ConnectE2EE(ctx); err != nil {
		return Sent{}, err
	}
	up, err := s.wa.Upload(ctx, data, mt)
	if err != nil {
		return Sent{}, fmt.Errorf("upload: %w", err)
	}
	// Messenger refuses media without a thumbnail block (mautrix-meta msgconv/to-whatsapp.go reuploadMediaToWhatsApp).
	tr := &waMediaTransport.WAMediaTransport{
		Integral: &waMediaTransport.WAMediaTransport_Integral{FileSHA256: up.FileSHA256, MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256,
			DirectPath: &up.DirectPath, MediaKeyTimestamp: proto.Int64(time.Now().Unix())},
		Ancillary: &waMediaTransport.WAMediaTransport_Ancillary{FileLength: proto.Uint64(uint64(len(data))), Mimetype: &mime, ObjectID: &up.ObjectID,
			Thumbnail: &waMediaTransport.WAMediaTransport_Ancillary_Thumbnail{ThumbnailWidth: proto.Uint32(400), ThumbnailHeight: proto.Uint32(400)}},
	}
	text := &waCommon.MessageText{}
	if caption != "" {
		text = &waCommon.MessageText{Text: &caption}
	}
	var content waConsumerApplication.ConsumerApplication_Content_Content
	switch kind {
	case "image":
		m := &waConsumerApplication.ConsumerApplication_ImageMessage{Caption: text}
		err = m.Set(&waMediaTransport.ImageTransport{Integral: &waMediaTransport.ImageTransport_Integral{Transport: tr}, Ancillary: &waMediaTransport.ImageTransport_Ancillary{Height: proto.Uint32(400), Width: proto.Uint32(400)}})
		content = &waConsumerApplication.ConsumerApplication_Content_ImageMessage{ImageMessage: m}
	case "video":
		m := &waConsumerApplication.ConsumerApplication_VideoMessage{Caption: text}
		err = m.Set(&waMediaTransport.VideoTransport{Integral: &waMediaTransport.VideoTransport_Integral{Transport: tr}, Ancillary: &waMediaTransport.VideoTransport_Ancillary{Height: proto.Uint32(400), Width: proto.Uint32(400), Caption: text}})
		content = &waConsumerApplication.ConsumerApplication_Content_VideoMessage{VideoMessage: m}
	case "audio":
		m := &waConsumerApplication.ConsumerApplication_AudioMessage{PTT: proto.Bool(false)}
		err = m.Set(&waMediaTransport.AudioTransport{Integral: &waMediaTransport.AudioTransport_Integral{Transport: tr}, Ancillary: &waMediaTransport.AudioTransport_Ancillary{}})
		content = &waConsumerApplication.ConsumerApplication_Content_AudioMessage{AudioMessage: m}
	default:
		m := &waConsumerApplication.ConsumerApplication_DocumentMessage{FileName: &name}
		err = m.Set(&waMediaTransport.DocumentTransport{Integral: &waMediaTransport.DocumentTransport_Integral{Transport: tr}, Ancillary: &waMediaTransport.DocumentTransport_Ancillary{}})
		content = &waConsumerApplication.ConsumerApplication_Content_DocumentMessage{DocumentMessage: m}
	}
	if err != nil {
		return Sent{}, err
	}
	sent, err := s.sendE2EE(ctx, chat, consumer(&waConsumerApplication.ConsumerApplication_Content{Content: content}), rm)
	if err != nil {
		return Sent{}, err
	}
	n := ""
	if kind == "document" {
		n = name
	}
	s.recordSent(chat, sent, kind, caption, mediaOf(kind, n, tr).json(), replyTo)
	return sent, nil
}

// FileOf is the part-th file of a message (from 1) and how many it has.
func FileOf(m store.Message, part int) (Media, int, error) {
	var med Media
	if m.MediaJSON == "" || json.Unmarshal([]byte(m.MediaJSON), &med) != nil {
		return med, 0, fmt.Errorf("message %s has no media", m.ID)
	}
	files := med.Files()
	if len(files) == 0 {
		return med, 0, fmt.Errorf("message %s is a shared card, not a file: %s", m.ID, firstNonEmpty(med.URL, med.Name))
	}
	if part < 1 || part > len(files) {
		return med, len(files), fmt.Errorf("message %s has no file %d: it has %d", m.ID, part, len(files))
	}
	return files[part-1], len(files), nil
}

// Download returns the bytes of the part-th file of a stored message, a suggested file name and how many files the message has.
func (s *Session) Download(ctx context.Context, m store.Message, part int) ([]byte, string, int, error) {
	med, n, err := FileOf(m, part)
	if err != nil {
		return nil, "", n, err
	}
	name := filepath.Base(med.Name) // the sender chose it: never let it climb out of the target directory
	if med.Name == "" || name == "." || name == ".." || name == string(filepath.Separator) {
		name = m.ID + extFor(med.Mime, med.Type)
	}
	if part > 1 { // files of one message may share a name
		name = strconv.Itoa(part) + "-" + name
	}
	if med.URL != "" {
		resp, err := s.httpGet(ctx, med.URL)
		if err != nil {
			return nil, "", n, err
		}
		return resp, name, n, nil
	}
	raw, err := base64.StdEncoding.DecodeString(med.Transport)
	if err != nil {
		return nil, "", n, err
	}
	var tr waMediaTransport.WAMediaTransport
	if err = proto.Unmarshal(raw, &tr); err != nil {
		return nil, "", n, err
	}
	if err = s.ConnectE2EE(ctx); err != nil {
		return nil, "", n, err
	}
	mt := mediaTypes[med.Type]
	if med.Type == "sticker" {
		mt = whatsmeow.MediaImage
	}
	data, err := s.wa.DownloadFB(ctx, tr.GetIntegral(), mt)
	return data, name, n, err
}

// maxDownload caps a plain-chat attachment held in memory.
var maxDownload int64 = 256 << 20

func (s *Session) httpGet(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", useragent.UserAgent) // the same browser identity as the rest of the session
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDownload+1))
	if err == nil && int64(len(data)) > maxDownload {
		return nil, fmt.Errorf("download: larger than %d MB, refusing", maxDownload>>20)
	}
	return data, err
}

func extFor(mime, kind string) string {
	switch {
	case strings.HasPrefix(mime, "image/jpeg"):
		return ".jpg"
	case strings.HasPrefix(mime, "image/png"):
		return ".png"
	case strings.HasPrefix(mime, "text/plain"):
		return ".txt"
	case strings.HasPrefix(mime, "application/pdf"):
		return ".pdf"
	case strings.HasPrefix(mime, "video/mp4"):
		return ".mp4"
	case strings.HasPrefix(mime, "audio/"):
		return ".m4a"
	}
	return ""
}

// ErrBanned wraps an account restriction Meta announced on a socket (temporary ban, connect failure).
var ErrBanned = errors.New("Meta restricted this account")

// Blocked reports errors after which Meta wants the user in the official app (checkpoint, challenge, consent, suspension, rate limit).
func Blocked(err error) bool {
	return errors.Is(err, httpclient.ErrCheckpointRequired) || errors.Is(err, httpclient.ErrChallengeRequired) ||
		errors.Is(err, httpclient.ErrConsentRequired) || errors.Is(err, httpclient.ErrAccountSuspended) ||
		errors.Is(err, httpclient.ErrRateLimited) || errors.Is(err, whatsmeow.ErrIQRateOverLimit) || errors.Is(err, ErrBanned)
}

// StalePage says whether Facebook refused a request because the cached Messenger page is too old.
func StalePage(err error) bool { return errors.Is(err, types.ErrPleaseReloadPage) }

// LoggedOut reports errors meaning the cookies are dead and the account must log in again.
func LoggedOut(err error) bool {
	return errors.Is(err, httpclient.ErrTokenInvalidated) || errors.Is(err, httpclient.ErrUserIDIsZero) ||
		errors.Is(err, messagix.ErrICDCUnauthorized) || dgw.IsUnauthorized(err)
}
