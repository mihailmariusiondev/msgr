package meta

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-meta/pkg/messagix/methods"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/mihailmariusiondev/msgr/internal/store"
)

// This file holds the chat-management writes of the Messenger web client: edit, unsend, remove for me, mute, delete a chat,
// group name/members/admins, block, and the people search. Plain chats go through LightSpeed tasks, encrypted ones through the
// Signal/whatsmeow socket (the same split mautrix-meta's connector/handlematrix.go makes).

// waKey is the message key of a stored message in an encrypted chat.
func waKey(chat store.Chat, target store.Message) *waCommon.MessageKey {
	key := &waCommon.MessageKey{RemoteJID: proto.String(ChatJID(chat).String()), ID: proto.String(target.ID)}
	if target.FromMe {
		key.FromMe = proto.Bool(true)
	}
	if chat.Kind == "group" {
		key.Participant = proto.String(waTypes.JID{User: target.SenderID, Server: waTypes.MessengerServer}.String())
	}
	return key
}

func (s *Session) needThread(ctx context.Context, chat store.Chat) error {
	if chat.ThreadKey == 0 {
		return errors.New("unknown LightSpeed thread: run `msgr sync --once` first")
	}
	return s.ConnectLS(ctx)
}

// lsTask runs one LightSpeed write and returns its response table. A transport failure may mean it landed, and an error row inside the answer
// is no known refusal either.
func (s *Session) lsTask(ctx context.Context, t socket.Task) (*table.LSTable, error) {
	s.wire()
	resp, err := s.exec(ctx, t)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnconfirmed, err)
	}
	if resp == nil {
		return nil, fmt.Errorf("%w: Meta answered nothing", ErrUnconfirmed)
	}
	for _, f := range resp.LSHandleFailedTask {
		return nil, fmt.Errorf("%w: Meta answered that the task failed: %s", ErrUnconfirmed, firstNonEmpty(f.Message, "unknown error"))
	}
	for _, e := range resp.LSIssueNewError {
		return nil, fmt.Errorf("%w: Meta answered with error %d: %s", ErrUnconfirmed, e.ErrorCode, firstNonEmpty(e.ErrorMessage, e.ErrorTitle, "unknown error"))
	}
	return resp, nil
}

// Edit replaces the text of one of my own messages.
func (s *Session) Edit(ctx context.Context, chat store.Chat, target store.Message, text string) (Sent, error) {
	if !target.FromMe {
		return Sent{}, errors.New("only your own messages can be edited")
	}
	if target.Kind != "text" {
		return Sent{}, fmt.Errorf("only text messages can be edited, this one is %s", target.Kind)
	}
	var sent Sent
	if chat.E2EE {
		now := time.Now().UnixMilli()
		var err error
		sent, err = s.sendE2EE(ctx, chat, &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
			Payload: &waConsumerApplication.ConsumerApplication_Payload_Content{Content: &waConsumerApplication.ConsumerApplication_Content{
				Content: &waConsumerApplication.ConsumerApplication_Content_EditMessage{EditMessage: &waConsumerApplication.ConsumerApplication_EditMessage{
					Key: waKey(chat, target), Message: &waCommon.MessageText{Text: &text}, TimestampMS: &now}}}}}}, nil)
		if err != nil {
			return Sent{}, err
		}
		sent.ID = target.ID // the id of the message, not of the edit stanza
	} else {
		if err := s.needThread(ctx, chat); err != nil {
			return Sent{}, err
		}
		resp, err := s.lsTask(ctx, &socket.EditMessageTask{MessageID: target.ID, Text: text})
		if err != nil {
			return Sent{}, err
		}
		ok := false
		for _, e := range resp.LSEditMessage {
			ok = ok || (e.MessageID == target.ID && e.Text == text)
		}
		if !ok { // Meta sometimes answers with the old text and corrects it a moment later (mautrix-meta waits 5 s for that)
			return Sent{}, fmt.Errorf("%w: Meta did not confirm the edit", ErrUnconfirmed)
		}
		sent = Sent{ID: target.ID, TS: time.Now()}
	}
	return sent, s.DB.UpdateBody(chat.ID, target.ID, text)
}

// Unsend takes one of my own messages back for everyone.
func (s *Session) Unsend(ctx context.Context, chat store.Chat, target store.Message) (Sent, error) {
	if !target.FromMe {
		return Sent{}, errors.New("only your own messages can be unsent (use `send remove` to hide someone else's for you)")
	}
	var sent Sent
	if chat.E2EE {
		var err error
		sent, err = s.sendE2EE(ctx, chat, &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
			Payload: &waConsumerApplication.ConsumerApplication_Payload_ApplicationData{ApplicationData: &waConsumerApplication.ConsumerApplication_ApplicationData{
				ApplicationContent: &waConsumerApplication.ConsumerApplication_ApplicationData_Revoke{Revoke: &waConsumerApplication.ConsumerApplication_RevokeMessage{
					Key: waKey(chat, target)}}}}}}, &waMsgApplication.MessageApplication_Metadata{})
		if err != nil {
			return Sent{}, err
		}
		sent.ID = target.ID
	} else {
		if err := s.needThread(ctx, chat); err != nil {
			return Sent{}, err
		}
		if _, err := s.lsTask(ctx, &socket.DeleteMessageTask{MessageId: target.ID}); err != nil {
			return Sent{}, err
		}
		sent = Sent{ID: target.ID, TS: time.Now()}
	}
	return sent, s.DB.DeleteMessage(chat.ID, target.ID)
}

// RemoveForMe hides a message (mine or not) from this account only. Meta keeps that state in the account's thread, which only
// plain chats have here: an encrypted chat keeps it in an app-state the protocol library does not expose.
func (s *Session) RemoveForMe(ctx context.Context, chat store.Chat, target store.Message) error {
	if chat.E2EE {
		return errors.New("removing a message for yourself is not supported in encrypted chats (use `send unsend` for your own messages)")
	}
	if err := s.needThread(ctx, chat); err != nil {
		return err
	}
	if _, err := s.lsTask(ctx, &socket.DeleteMessageMeOnlyTask{ThreadKey: chat.ThreadKey, MessageId: target.ID}); err != nil {
		return err
	}
	return s.DB.DeleteMessage(chat.ID, target.ID)
}

// Mute silences a plain chat until the given unix-ms time (-1 until unmuted, 0 unmutes). Meta confirms by pushing the new setting
// as an event (LSUpdateThreadMuteSetting, stored by handleTable): no event within 10 s means it did not apply. Encrypted chats are
// refused by the caller: their mute task is accepted and silently ignored (captured live).
func (s *Session) Mute(ctx context.Context, chat store.Chat, until int64) error {
	if err := s.needThread(ctx, chat); err != nil {
		return err
	}
	if _, err := s.lsTask(ctx, &socket.MuteThreadTask{ThreadKey: chat.ThreadKey, MuteExpireTimeMS: until, SyncGroup: 1}); err != nil {
		return err
	}
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); {
		if c, err := s.DB.GetChat(chat.ID); err == nil && (c.MutedUntil == until || (until > 0 && c.MutedUntil > until-5000 && c.MutedUntil < until+5000)) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("%w: Meta did not confirm the mute setting", ErrUnconfirmed)
}

// DeleteChat deletes a conversation from this account. A group is left first, as the web client does; the other people keep the chat.
func (s *Session) DeleteChat(ctx context.Context, chat store.Chat) error {
	if chat.Kind == "group" {
		// already out of it (left earlier with `group leave`): Meta answers 403 to a second leave, which is no reason to keep the chat
		if err := s.LeaveGroup(ctx, chat); err != nil && !errors.Is(err, whatsmeow.ErrIQForbidden) && !errors.Is(err, whatsmeow.ErrNotInGroup) {
			return err
		}
	}
	if chat.ThreadKey == 0 && !chat.E2EE {
		return errors.New("unknown LightSpeed thread: run `msgr sync --once` first")
	}
	if err := s.ConnectLS(ctx); err != nil {
		return err
	}
	key, sync := chat.ThreadKey, int64(1)
	if chat.E2EE {
		sync = 95
		if key == 0 { // an encrypted group is its own thread id
			key, _ = strconv.ParseInt(chat.ID, 10, 64)
		}
	}
	if _, err := s.lsTask(ctx, &socket.DeleteThreadTask{ThreadKey: key, SyncGroup: sync}); err != nil {
		return err
	}
	return s.DB.DeleteChat(chat.ID)
}

func idsOf(members []string) ([]int64, error) {
	out := make([]int64, 0, len(members))
	for _, m := range members {
		n, err := strconv.ParseInt(m, 10, 64)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("%q is not a Facebook id", m)
		}
		out = append(out, n)
	}
	return out, nil
}

func (s *Session) needGroup(chat store.Chat) error {
	if chat.Kind != "group" {
		return fmt.Errorf("%s is not a group", chat.ID)
	}
	return nil
}

// GroupRename sets a group's name.
func (s *Session) GroupRename(ctx context.Context, chat store.Chat, name string) error {
	if err := s.needGroup(chat); err != nil {
		return err
	}
	if chat.E2EE {
		if err := s.ConnectE2EE(ctx); err != nil {
			return err
		}
		undo := s.wire()
		if err := s.wa.SetGroupName(ctx, ChatJID(chat), name); err != nil {
			return s.waErr(err, undo)
		}
	} else {
		if err := s.needThread(ctx, chat); err != nil {
			return err
		}
		if _, err := s.lsTask(ctx, &socket.RenameThreadTask{ThreadKey: chat.ThreadKey, ThreadName: name, SyncGroup: 1}); err != nil {
			return err
		}
	}
	return s.DB.UpsertChat(store.Chat{ID: chat.ID, Name: name})
}

// GroupMembers adds or removes people (Facebook ids).
func (s *Session) GroupMembers(ctx context.Context, chat store.Chat, ids []string, remove bool) error {
	if err := s.needGroup(chat); err != nil {
		return err
	}
	nums, err := idsOf(ids)
	if err != nil {
		return err
	}
	if chat.E2EE {
		if err = s.ConnectE2EE(ctx); err != nil {
			return err
		}
		jids := make([]waTypes.JID, len(ids))
		for i, id := range ids {
			jids[i] = waTypes.JID{User: id, Server: waTypes.MessengerServer}
		}
		action := whatsmeow.ParticipantChangeAdd
		if remove {
			action = whatsmeow.ParticipantChangeRemove
		}
		undo := s.wire()
		res, err := s.wa.UpdateGroupParticipants(ctx, ChatJID(chat), jids, action)
		if err != nil {
			return s.waErr(err, undo)
		}
		if err = s.participantsErr(res, undo); err != nil {
			return err
		}
	} else {
		if err = s.needThread(ctx, chat); err != nil {
			return err
		}
		if remove {
			for _, n := range nums {
				if _, err = s.lsTask(ctx, &socket.RemoveParticipantTask{ThreadID: chat.ThreadKey, ContactID: n}); err != nil {
					return err
				}
			}
		} else if _, err = s.lsTask(ctx, &socket.AddParticipantsTask{ThreadKey: chat.ThreadKey, ContactIDs: nums, SyncGroup: 1}); err != nil {
			return err
		}
	}
	for _, id := range ids {
		_ = s.DB.SetMember(chat.ID, id, false, remove)
	}
	return nil
}

// LeaveGroup leaves a group: the chat stays listed until it is deleted.
func (s *Session) LeaveGroup(ctx context.Context, chat store.Chat) error {
	if err := s.needGroup(chat); err != nil {
		return err
	}
	if chat.E2EE {
		if err := s.ConnectE2EE(ctx); err != nil {
			return err
		}
		undo := s.wire()
		if err := s.wa.LeaveGroup(ctx, ChatJID(chat)); err != nil {
			return s.waErr(err, undo)
		}
	} else {
		if err := s.needThread(ctx, chat); err != nil {
			return err
		}
		if _, err := s.lsTask(ctx, &socket.RemoveParticipantTask{ThreadID: chat.ThreadKey, ContactID: s.Saved.UserID}); err != nil {
			return err
		}
	}
	return s.DB.SetMember(chat.ID, s.SelfID(), false, true)
}

// GroupAdmin makes someone a group admin, or (revoke) takes it away.
func (s *Session) GroupAdmin(ctx context.Context, chat store.Chat, id string, revoke bool) error {
	if err := s.needGroup(chat); err != nil {
		return err
	}
	nums, err := idsOf([]string{id})
	if err != nil {
		return err
	}
	if chat.E2EE {
		if err = s.ConnectE2EE(ctx); err != nil {
			return err
		}
		action := whatsmeow.ParticipantChangePromote
		if revoke {
			action = whatsmeow.ParticipantChangeDemote
		}
		undo := s.wire()
		res, err := s.wa.UpdateGroupParticipants(ctx, ChatJID(chat), []waTypes.JID{{User: id, Server: waTypes.MessengerServer}}, action)
		if err != nil {
			return s.waErr(err, undo)
		}
		if err = s.participantsErr(res, undo); err != nil {
			return err
		}
	} else {
		if err = s.needThread(ctx, chat); err != nil {
			return err
		}
		is := 1
		if revoke {
			is = 0
		}
		if _, err = s.lsTask(ctx, &socket.UpdateAdminTask{ThreadKey: chat.ThreadKey, ContactID: nums[0], IsAdmin: is}); err != nil {
			return err
		}
	}
	return s.DB.SetMember(chat.ID, id, !revoke, false)
}

// GroupInfo reads an encrypted group's name and participants live and stores them; a plain group's list is whatever sync saw.
func (s *Session) GroupInfo(ctx context.Context, chat store.Chat) ([]store.Member, error) {
	if err := s.needGroup(chat); err != nil {
		return nil, err
	}
	if chat.E2EE {
		if err := s.ConnectE2EE(ctx); err != nil {
			return nil, err
		}
		info, err := s.wa.GetGroupInfo(ctx, ChatJID(chat))
		if err != nil {
			return nil, fmt.Errorf("group info: %w", err)
		}
		ms := make([]store.Member, 0, len(info.Participants))
		for _, p := range info.Participants {
			ms = append(ms, store.Member{ID: p.JID.User, Admin: p.IsAdmin || p.IsSuperAdmin})
		}
		if err = s.DB.ReplaceMembers(chat.ID, ms); err != nil {
			return nil, err
		}
		_ = s.DB.UpsertChat(store.Chat{ID: chat.ID, Name: info.Name})
	}
	return s.DB.Members(chat.ID)
}

// CreatePlainGroup makes a group that is not end-to-end encrypted (what Messenger's web client creates), the way the web
// client does: one LightSpeed task, answered with the real thread key.
func (s *Session) CreatePlainGroup(ctx context.Context, name string, members []string) (store.Chat, error) {
	nums, err := idsOf(members)
	if err != nil {
		return store.Chat{}, err
	}
	if err = s.ConnectLS(ctx); err != nil {
		return store.Chat{}, err
	}
	tmp, otid := methods.GenerateEpochID(), methods.GenerateEpochID()
	resp, err := s.lsTask(ctx, &socket.CreateGroupTask{Participants: nums, SendPayload: socket.CreateGroupPayload{ThreadID: tmp, OTID: strconv.FormatInt(otid, 10), SendType: 8}})
	if err != nil {
		return store.Chat{}, err
	}
	var key int64
	for _, r := range resp.LSReplaceOptimisticThread {
		if r.ThreadKey1 == tmp {
			key = r.ThreadKey2
		}
	}
	if key == 0 {
		return store.Chat{}, fmt.Errorf("%w: Meta did not return the new thread", ErrUnconfirmed)
	}
	c := store.Chat{ID: strconv.FormatInt(key, 10), Kind: "group", ThreadKey: key, LastTS: time.Now().UnixMilli()}
	if err = s.DB.UpsertChat(c); err != nil {
		return c, err
	}
	if name != "" {
		c.Name = name
		if err = s.GroupRename(ctx, c, name); err != nil {
			return c, err
		}
	}
	return c, nil
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// Block blocks or unblocks one person.
func (s *Session) Block(ctx context.Context, id string, unblock bool) error {
	nums, err := idsOf([]string{id})
	if err != nil {
		return err
	}
	if err = s.ConnectLS(ctx); err != nil {
		return err
	}
	action := 1
	if unblock {
		action = 0
	}
	undo := s.wire()
	resp, err := s.lsTask(ctx, &socket.SetUserBlockStatusTask{BlockeeID: nums[0], RequestID: uuid.NewString(), UserBlockAction: action})
	if err != nil {
		return err
	}
	for _, r := range resp.LSResetUserBlockStatus {
		if r.ContactID == nums[0] && r.Success {
			return nil
		}
		if r.ContactID == nums[0] {
			undo()
			return errors.New("Meta rejected the block change")
		}
	}
	return fmt.Errorf("%w: Meta did not confirm the block change", ErrUnconfirmed)
}

// Person is one result of the people search.
type Person struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Kind    string `json:"kind"` // person, group or page
	Context string `json:"context,omitempty"`
	CanDM   bool   `json:"can_message"`
	Blocked bool   `json:"blocked,omitempty"`
}

// Search asks Meta's people search (the "To:" box of a new message) and stores the names it returns.
func (s *Session) Search(ctx context.Context, query string) ([]Person, error) {
	if err := s.ConnectLS(ctx); err != nil {
		return nil, err
	}
	resp, err := s.cli.ExecuteTasks(ctx, &socket.SearchUserTask{Query: query, SurfaceType: 5, SupportedTypes: []table.SearchType{
		table.SearchTypeContact, table.SearchTypeGroup, table.SearchTypePage, table.SearchTypeNonContact}})
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	var out []Person
	for _, r := range resp.LSInsertSearchResult {
		p := Person{ID: r.ResultId, Name: r.DisplayName, Kind: "person", Context: r.ContextLine, CanDM: r.CanViewerMessage || (r.OtherUserId != 0 && r.BlockedByViewerStatus == 0), Blocked: r.BlockedByViewerStatus != 0}
		switch {
		case r.ThreadType.IsOneToOne():
			if id := r.GetFBID(); id != 0 {
				p.ID = strconv.FormatInt(id, 10)
				_ = s.DB.UpsertContact(store.Contact{ID: p.ID, Name: r.DisplayName})
			}
		case r.Type_ == table.SearchTypePage:
			p.Kind = "page"
		default:
			p.Kind = "group"
		}
		out = append(out, p)
	}
	return out, nil
}

// SetDisappearing sets the disappearing-message timer of an encrypted one-to-one chat (0 turns it off).
func (s *Session) SetDisappearing(ctx context.Context, chat store.Chat, d time.Duration) error {
	if !chat.E2EE || chat.Kind != "dm" {
		return errors.New("a disappearing-message timer can only be set on an encrypted one-to-one chat")
	}
	if err := s.ConnectE2EE(ctx); err != nil {
		return err
	}
	undo := s.wire()
	_, err := s.wa.SendFBMessage(ctx, ChatJID(chat), nil, &waMsgApplication.MessageApplication_Metadata{
		Ephemeral: &waMsgApplication.MessageApplication_Metadata_ChatEphemeralSetting{
			ChatEphemeralSetting: &waMsgApplication.MessageApplication_EphemeralSetting{
				EphemeralExpiration:     proto.Uint32(uint32(d.Seconds())),
				EphemeralityType:        waMsgApplication.MessageApplication_EphemeralSetting_UNKNOWN.Enum(),
				IsEphemeralSettingReset: proto.Bool(false),
			}}}, whatsmeow.SendRequestExtra{ID: newStanzaID()})
	if err != nil {
		return s.waErr(err, undo)
	}
	return nil
}

// SendLocation shares a map point in an encrypted chat.
func (s *Session) SendLocation(ctx context.Context, chat store.Chat, lat, lng float64, name string) (Sent, error) {
	if !chat.E2EE {
		return Sent{}, errors.New("sharing a location is supported in encrypted chats only")
	}
	if lat < -90 || lat > 90 || lng < -180 || lng > 180 {
		return Sent{}, fmt.Errorf("latitude %v / longitude %v is not a place on Earth", lat, lng)
	}
	loc := &waConsumerApplication.ConsumerApplication_Location{DegreesLatitude: &lat, DegreesLongitude: &lng}
	if name != "" {
		loc.Name = &name
	}
	sent, err := s.sendE2EE(ctx, chat, consumer(&waConsumerApplication.ConsumerApplication_Content{
		Content: &waConsumerApplication.ConsumerApplication_Content_LocationMessage{LocationMessage: &waConsumerApplication.ConsumerApplication_LocationMessage{Location: loc}}}), nil)
	if err != nil {
		return Sent{}, err
	}
	s.recordSent(chat, sent, "location", locationBody(lat, lng, name), "", "")
	return sent, nil
}

func locationBody(lat, lng float64, name string) string {
	b := strconv.FormatFloat(lat, 'f', -1, 64) + "," + strconv.FormatFloat(lng, 'f', -1, 64)
	if name != "" {
		b += " " + name
	}
	return b
}
