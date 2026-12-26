package meta

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"go.mau.fi/whatsmeow/proto/waArmadilloApplication"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMediaTransport"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/mihailmariusiondev/msgr/internal/store"
)

// Media is what messages.media_json holds: enough to download the file later without the original event.
type Media struct {
	Type      string  `json:"type"` // image video audio document sticker card (a shared link or post: Name is its title, there is no file)
	Mime      string  `json:"mime,omitempty"`
	Name      string  `json:"name,omitempty"`
	Size      uint64  `json:"size,omitempty"`
	Transport string  `json:"transport,omitempty"` // base64 WAMediaTransport (E2EE chats)
	URL       string  `json:"url,omitempty"`       // plain https URL (LightSpeed chats)
	ID        string  `json:"id,omitempty"`        // tells one attachment from the next when Meta repeats a row (LightSpeed chats)
	More      []Media `json:"more,omitempty"`      // the message's other attachments (LightSpeed chats)
}

// Files are the downloadable ones, in order.
func (m Media) Files() (out []Media) {
	for _, f := range append([]Media{m}, m.More...) {
		if f.Type != "card" {
			out = append(out, f)
		}
	}
	return out
}

func (m Media) json() string {
	b, _ := json.Marshal(m)
	return string(b)
}

func (s *Session) put(m store.Message, c store.Chat) error {
	if err := s.DB.UpsertChat(c); err != nil {
		s.log.Err(err).Msg("store chat")
		return err
	}
	if err := s.DB.UpsertMessage(m); err != nil {
		s.log.Err(err).Msg("store message")
		return err
	}
	if s.Notify != nil {
		s.Notify(m)
	}
	return nil
}

func kindOfJID(j waTypes.JID) string {
	if j.Server == waTypes.GroupServer {
		return "group"
	}
	return "dm"
}

// ownedBy reports whether the stored message was written by sender: only its author may edit or unsend it.
// An unknown message is skipped too (nothing to edit).
func (s *Session) ownedBy(chat, id, sender string) bool {
	m, err := s.DB.GetMessage(id, chat)
	return err == nil && m.SenderID == sender
}

// handleFB stores one decrypted Armadillo/Consumer message. It returns false when storing failed, so whatsmeow
// does not acknowledge it and Meta redelivers instead of the message being lost.
func (s *Session) handleFB(evt *events.FBMessage) bool {
	chat := evt.Info.Chat
	c := store.Chat{ID: chat.User, JID: chat.String(), Kind: kindOfJID(chat), E2EE: true}
	sender := evt.Info.Sender.User
	if chat.Server != waTypes.GroupServer && !evt.Info.IsFromMe {
		s.nameIfUnknown(chat.User)
	}
	if evt.Info.IsFromMe {
		sender = s.SelfID()
	}
	m := store.Message{
		ChatID: chat.User, ID: evt.Info.ID, SenderID: sender, TS: evt.Info.Timestamp.UnixMilli(),
		FromMe: evt.Info.IsFromMe, Kind: "text", Transport: "e2ee",
		ReplyTo: evt.FBApplication.GetMetadata().GetQuotedMessage().GetStanzaID(),
	}
	switch app := evt.Message.(type) {
	case *waConsumerApplication.ConsumerApplication:
		if rev := app.GetPayload().GetApplicationData().GetRevoke(); rev != nil {
			if s.ownedBy(chat.User, rev.GetKey().GetID(), sender) {
				return s.DB.DeleteMessage(chat.User, rev.GetKey().GetID()) == nil
			}
			return true
		}
		var decodeErr error // an attachment whose transport cannot be read keeps its kind and caption, without a file
		switch ct := app.GetPayload().GetContent().GetContent().(type) {
		case *waConsumerApplication.ConsumerApplication_Content_MessageText:
			m.Body = ct.MessageText.GetText()
		case *waConsumerApplication.ConsumerApplication_Content_ExtendedTextMessage:
			m.Body = ct.ExtendedTextMessage.GetText().GetText()
		case *waConsumerApplication.ConsumerApplication_Content_ReactionMessage:
			r := ct.ReactionMessage
			if err := s.DB.SetReaction(chat.User, r.GetKey().GetID(), sender, r.GetText(), m.TS); err != nil {
				s.log.Err(err).Msg("store reaction")
				return false
			}
			return true
		case *waConsumerApplication.ConsumerApplication_Content_EditMessage:
			if id := ct.EditMessage.GetKey().GetID(); s.ownedBy(chat.User, id, sender) {
				return s.DB.UpdateBody(chat.User, id, ct.EditMessage.GetMessage().GetText()) == nil
			}
			return true
		case *waConsumerApplication.ConsumerApplication_Content_ImageMessage:
			m.Kind, m.Body = "image", ct.ImageMessage.GetCaption().GetText()
			t, err := ct.ImageMessage.Decode()
			if decodeErr = err; err == nil {
				m.MediaJSON = mediaOf("image", "", t.GetIntegral().GetTransport()).json()
			}
		case *waConsumerApplication.ConsumerApplication_Content_VideoMessage:
			m.Kind, m.Body = "video", ct.VideoMessage.GetCaption().GetText()
			t, err := ct.VideoMessage.Decode()
			if decodeErr = err; err == nil {
				m.MediaJSON = mediaOf("video", "", t.GetIntegral().GetTransport()).json()
			}
		case *waConsumerApplication.ConsumerApplication_Content_AudioMessage:
			m.Kind = "audio"
			t, err := ct.AudioMessage.Decode()
			if decodeErr = err; err == nil {
				m.MediaJSON = mediaOf("audio", "", t.GetIntegral().GetTransport()).json()
			}
		case *waConsumerApplication.ConsumerApplication_Content_LocationMessage:
			l := ct.LocationMessage.GetLocation()
			m.Kind, m.Body = "location", locationBody(l.GetDegreesLatitude(), l.GetDegreesLongitude(), l.GetName())
		case *waConsumerApplication.ConsumerApplication_Content_StickerMessage:
			m.Kind = "sticker"
			t, err := ct.StickerMessage.Decode()
			if decodeErr = err; err == nil {
				m.MediaJSON = mediaOf("sticker", "", t.GetIntegral().GetTransport()).json()
			}
		case *waConsumerApplication.ConsumerApplication_Content_DocumentMessage:
			m.Kind, m.Body = "document", ""
			t, err := ct.DocumentMessage.Decode()
			if decodeErr = err; err == nil {
				m.MediaJSON = mediaOf("document", ct.DocumentMessage.GetFileName(), t.GetIntegral().GetTransport()).json()
			}
		default:
			m.Kind, m.Body = "other", "[unsupported message]"
		}
		if decodeErr != nil {
			s.log.Err(decodeErr).Str("id", m.ID).Str("kind", m.Kind).Msg("read attachment")
		}
	case *waArmadilloApplication.Armadillo:
		if app.GetPayload().GetApplicationData().GetMetadataSync() != nil {
			return true // account bookkeeping sent between own devices
		}
		m.Kind, m.Body = "other", "[unsupported armadillo message]"
	default:
		m.Kind, m.Body = "other", "[unsupported message]"
		if eph := evt.FBApplication.GetMetadata().GetChatEphemeralSetting(); eph != nil && evt.Message == nil { // no content, only the new disappearing-message timer (captured live)
			m.Body = "[disappearing messages: " + map[bool]string{true: "off", false: strconv.Itoa(int(eph.GetEphemeralExpiration())) + " s"}[eph.GetEphemeralExpiration() == 0] + "]"
		}
	}
	return s.put(m, c) == nil
}

func mediaOf(kind, name string, t *waMediaTransport.WAMediaTransport) Media {
	raw, _ := proto.Marshal(t)
	return Media{Type: kind, Name: name, Mime: t.GetAncillary().GetMimetype(), Size: t.GetAncillary().GetFileLength(), Transport: base64.StdEncoding.EncodeToString(raw)}
}

func (s *Session) handleUndecryptable(evt *events.UndecryptableMessage) {
	if evt.DecryptFailMode == events.DecryptFailHide {
		return
	}
	chat := evt.Info.Chat
	_ = s.put(store.Message{
		ChatID: chat.User, ID: evt.Info.ID, SenderID: evt.Info.Sender.User, TS: evt.Info.Timestamp.UnixMilli(),
		FromMe: evt.Info.IsFromMe, Kind: "undecryptable", Body: "[could not decrypt]", Transport: "e2ee",
	}, store.Chat{ID: chat.User, JID: chat.String(), Kind: kindOfJID(chat), E2EE: true})
}

func kindOfThread(t table.ThreadType) string {
	switch t {
	case table.ONE_TO_ONE, table.ENCRYPTED_OVER_WA_ONE_TO_ONE, table.TINCAN_ONE_TO_ONE, table.CARRIER_MESSAGING_ONE_TO_ONE:
		return "dm"
	case table.GROUP_THREAD, table.ENCRYPTED_OVER_WA_GROUP, table.ROOM:
		return "group"
	case table.MARKETPLACE:
		return "marketplace"
	}
	return "other"
}

// handleTable folds one LightSpeed table (initial page load or live) into messages.db.
func (s *Session) handleTable(t *table.LSTable) {
	for _, h := range t.LSVerifyHybridThreadExists {
		jid := strconv.FormatInt(h.ThreadJID, 10)
		_ = s.DB.MapThread(h.ThreadKey, jid)
		_ = s.DB.UpsertChat(store.Chat{ID: jid, JID: waTypes.JID{User: jid, Server: waTypes.MessengerServer}.String(), Kind: kindOfThread(h.ThreadType), E2EE: true, ThreadKey: h.ThreadKey, LastTS: h.LastActivityTimestampMS})
	}
	for _, m := range t.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID {
		_ = s.DB.MapThread(m.ThreadKey, strconv.FormatInt(m.ThreadJID, 10))
	}
	// A thread first seen live (a group someone just created) has no LSDeleteThenInsertThread: its type and name arrive here.
	// Encrypted threads are keyed by their JID (LSVerifyHybridThreadExists), so a bare thread key would make a phantom chat.
	for _, v := range t.LSVerifyThreadExists {
		if !v.ThreadType.IsWhatsApp() {
			s.thread(v.ThreadKey, v.ThreadType, "", "", 0, 0)
		}
	}
	for _, g := range t.LSApplyNewGroupThread {
		if !g.ThreadType.IsWhatsApp() {
			s.thread(g.ThreadKey, g.ThreadType, "", "", g.LastActivityTimestampMs, 0)
		}
		if g.ThreadType == table.MARKETPLACE { // the seller's socket gets the thread but none of its messages: fetch the folder
			s.refetchFolder(g.ParentThreadKey)
		}
	}
	for _, n := range t.LSSyncUpdateThreadName {
		_ = s.DB.UpsertChat(store.Chat{ID: s.DB.ChatForThread(n.ThreadKey), ThreadKey: n.ThreadKey, Name: n.ThreadName})
	}
	for _, c := range t.LSDeleteThenInsertContact {
		_ = s.DB.UpsertContact(store.Contact{ID: strconv.FormatInt(c.Id, 10), Name: c.Name, Username: c.Username})
	}
	for _, c := range t.LSVerifyContactRowExists {
		_ = s.DB.UpsertContact(store.Contact{ID: strconv.FormatInt(c.ContactId, 10), Name: c.Name})
	}
	for _, th := range t.LSDeleteThenInsertThread {
		s.thread(th.ThreadKey, th.ThreadType, th.ThreadName, th.Snippet, th.LastActivityTimestampMs, th.LastReadWatermarkTimestampMs)
		_ = s.DB.SetMuted(s.DB.ChatForThread(th.ThreadKey), th.MuteExpireTimeMs)
	}
	for _, th := range t.LSUpdateOrInsertThread {
		s.thread(th.ThreadKey, th.ThreadType, th.ThreadName, th.Snippet, th.LastActivityTimestampMs, th.LastReadWatermarkTimestampMs)
		_ = s.DB.SetMuted(s.DB.ChatForThread(th.ThreadKey), th.MuteExpireTimeMs)
	}
	for _, m := range t.LSUpdateThreadMuteSetting {
		_ = s.DB.SetMuted(s.DB.ChatForThread(m.ThreadKey), m.MuteExpireTimeMS)
	}
	for _, p := range t.LSAddParticipantIdToGroupThread {
		_ = s.DB.SetMember(s.DB.ChatForThread(p.ThreadKey), strconv.FormatInt(p.ContactId, 10), p.IsAdmin, false)
	}
	for _, p := range t.LSRemoveParticipantFromThread {
		_ = s.DB.SetMember(s.DB.ChatForThread(p.ThreadKey), strconv.FormatInt(p.ParticipantId, 10), false, true)
	}
	for _, e := range t.LSEditMessage { // an edit made in a plain chat (the encrypted ones arrive as events)
		if m, err := s.DB.GetMessage(e.MessageID, ""); err == nil {
			_ = s.DB.UpdateBody(m.ChatID, e.MessageID, e.Text)
		}
	}
	for _, m := range t.LSHandleRepliesOnUnsend { // another person unsent a message in a plain chat (captured live: it arrives as an unsent DeleteThenInsertMessage)
		_ = s.DB.DeleteMessage(s.DB.ChatForThread(m.ThreadKey), m.MessageId)
	}
	for _, m := range t.LSDeleteThenInsertMessage {
		if m.IsUnsent {
			_ = s.DB.DeleteMessage(s.DB.ChatForThread(m.ThreadKey), m.MessageId)
		}
	}
	for _, m := range t.LSUpsertMessage {
		s.lsMessage(m.ThreadKey, m.MessageId, m.SenderId, m.Text, m.TimestampMs, m.ReplySourceId, m.IsUnsent)
	}
	for _, m := range t.LSInsertMessage {
		s.lsMessage(m.ThreadKey, m.MessageId, m.SenderId, m.Text, m.TimestampMs, m.ReplySourceId, m.IsUnsent)
	}
	for _, a := range t.LSInsertAttachment {
		s.lsAttachment(lsFile{a.ThreadKey, a.MessageId, a.AttachmentFbid, a.Filename, a.AttachmentMimeType, a.PlayableUrl, a.PreviewUrl, a.Filesize, a.TimestampMs})
	}
	// Documents, videos and audio of a plain chat arrive as blob attachments (captured live).
	for _, a := range t.LSInsertBlobAttachment {
		s.lsAttachment(lsFile{a.ThreadKey, a.MessageId, a.AttachmentFbid, a.Filename, a.AttachmentMimeType, a.PlayableUrl, a.PreviewUrl, a.Filesize, a.TimestampMs})
	}
	links := map[string]string{} // a card's link comes in its own row, matched by attachment (mautrix-meta table/wrappedmessage.go)
	for _, a := range t.LSInsertAttachmentCta {
		links[a.AttachmentFbid] = a.ActionUrl
	}
	for _, a := range t.LSInsertXmaAttachment {
		title, link := firstNonEmpty(a.TitleText, a.SubtitleText), unwrap(firstNonEmpty(links[a.AttachmentFbid], a.ActionUrl))
		s.attach(a.ThreadKey, a.MessageId, a.TimestampMs, Media{Type: "card", Name: title, URL: link, ID: firstNonEmpty(a.AttachmentFbid, link, title)})
	}
	for _, d := range t.LSDeleteMessage {
		_ = s.DB.DeleteMessage(s.DB.ChatForThread(d.ThreadKey), d.MessageId)
	}
	for _, r := range t.LSDeleteReaction { // a reaction taken back in a plain chat (captured live)
		_ = s.DB.SetReaction(s.DB.ChatForThread(r.ThreadKey), r.MessageId, strconv.FormatInt(r.ActorId, 10), "", 0)
	}
	for _, r := range t.LSUpsertReaction {
		_ = s.DB.SetReaction(s.DB.ChatForThread(r.ThreadKey), r.MessageId, strconv.FormatInt(r.ActorId, 10), r.Reaction, r.TimestampMs)
	}
	// Last, so the thread rows above have mapped hybrid keys to chats. Status 1 = the thread sits in the message request
	// folder (mautrix-meta handleDeleteThenInsertMessageRequest): Meta holds its encrypted messages until it is accepted.
	for _, r := range t.LSDeleteThenInsertMessageRequest {
		_ = s.DB.SetRequest(s.DB.ChatForThread(r.ThreadKey), r.MessageRequestStatus == 1)
	}
}

func (s *Session) thread(key int64, typ table.ThreadType, name, snippet string, last, read int64) {
	if key == 0 { // a drifted row without its thread key would create a ghost chat "0"
		return
	}
	c := store.Chat{ID: s.DB.ChatForThread(key), Kind: kindOfThread(typ), ThreadKey: key, Name: name, LastTS: last, LastReadTS: read, Snippet: snippet}
	if typ == table.ENCRYPTED_OVER_WA_ONE_TO_ONE || typ == table.ENCRYPTED_OVER_WA_GROUP {
		c.E2EE = true
		c.JID = waTypes.JID{User: c.ID, Server: waTypes.MessengerServer}.String()
		if typ == table.ENCRYPTED_OVER_WA_GROUP {
			c.JID = waTypes.JID{User: c.ID, Server: waTypes.GroupServer}.String()
		}
	}
	if kindOfThread(typ) == "dm" {
		c.Name = "" // a DM is named after its contact, not the thread
		if name != "" {
			_ = s.DB.UpsertContact(store.Contact{ID: c.ID, Name: name})
		}
	}
	if err := s.DB.UpsertChat(c); err != nil {
		s.log.Err(err).Msg("store thread")
	}
}

func (s *Session) lsMessage(thread int64, id string, sender int64, text string, ts int64, reply string, unsent bool) {
	if thread == 0 || id == "" { // a drifted row without its keys is skipped, not stored
		return
	}
	chat := s.DB.ChatForThread(thread)
	if unsent {
		_ = s.DB.DeleteMessage(chat, id)
		return
	}
	snd := strconv.FormatInt(sender, 10)
	_ = s.put(store.Message{
		ChatID: chat, ID: id, SenderID: snd, TS: ts, FromMe: snd == s.SelfID(), Kind: "text", Body: text, ReplyTo: reply, Transport: "ls",
	}, store.Chat{ID: chat, ThreadKey: thread})
}

// lsFile is what both LightSpeed attachment tables say about one file.
type lsFile struct {
	thread                                 int64
	msg, id, name, mime, playable, preview string
	size, ts                               int64
}

func (s *Session) lsAttachment(a lsFile) {
	url := a.playable
	if url == "" {
		url = a.preview
	}
	if url == "" {
		return
	}
	kind := "document"
	switch {
	case strings.HasPrefix(a.mime, "image"):
		kind = "image"
	case strings.HasPrefix(a.mime, "video"):
		kind = "video"
	case strings.HasPrefix(a.mime, "audio"):
		kind = "audio"
	}
	id := a.id
	if id == "" {
		id, _, _ = strings.Cut(url, "?") // the query is a signature that changes
	}
	s.attach(a.thread, a.msg, a.ts, Media{Type: kind, Mime: a.mime, Name: a.name, Size: uint64(a.size), URL: url, ID: id})
}

// attach adds one attachment to its message, or refreshes it when Meta repeats the row. A card with no text around it becomes the message's text.
func (s *Session) attach(thread int64, msg string, ts int64, med Media) {
	if thread == 0 || msg == "" { // a drifted row without its keys is skipped, not stored
		return
	}
	chat := s.DB.ChatForThread(thread)
	m, err := s.DB.GetMessage(msg, chat)
	known := err == nil
	if !known {
		m = store.Message{ChatID: chat, ID: msg, TS: ts, Transport: "ls"}
	}
	var all []Media
	var head Media
	if json.Unmarshal([]byte(m.MediaJSON), &head) == nil && head.ID != "" { // no id: stored by a version that kept one attachment, which Meta is now repeating
		all = append([]Media{head}, head.More...)
	}
	if i := slices.IndexFunc(all, func(x Media) bool { return x.ID == med.ID && x.Type == med.Type }); i >= 0 {
		all[i] = med
	} else {
		all = append(all, med)
	}
	if all[0].Type != "card" {
		m.Kind = all[0].Type
	} else if m.Body == "" {
		m.Kind, m.Body = "card", strings.TrimSpace(med.Name+" "+med.URL)
	}
	all[0].More = all[1:]
	m.MediaJSON = all[0].json()
	if known {
		_ = s.DB.UpsertMessage(m)
		return
	}
	_ = s.put(m, store.Chat{ID: chat})
}

// unwrap takes a shared address out of Facebook's redirect page.
func unwrap(link string) string {
	if u, err := url.Parse(link); err == nil && u.Path == "/l.php" {
		return firstNonEmpty(u.Query().Get("u"), link)
	}
	return link
}
