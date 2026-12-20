package meta

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/methods"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/mihailmariusiondev/msgr/internal/pace"
	"github.com/mihailmariusiondev/msgr/internal/store"
)

// marketplaceFolders are the parent thread keys of Marketplace chats: -2 on the seller's account, -12 on the buyer's
// (captured live on 11 Dec 2026, thread type MARKETPLACE = 5). The Messenger page only lists the folders that already hold
// a thread, and the seller's socket is not told about the messages of a new one, so msgr asks for both folders itself.
var marketplaceFolders = []int64{requestFolder, -12}

// requestFolder (Meta's "other", the web client's Requests) also holds message requests: a group made by someone with no relation to
// the account lands there, and its end-to-end encrypted messages are held until it is accepted. The page never lists it, and an
// encrypted thread only shows up when it is fetched in sync group 95 too (captured live on 12 Dec 2026).
const requestFolder = -2

// folderTasks are the fetches that list one folder: sync group 1 (plain threads), plus 95 (encrypted ones) for the request folder.
func folderTasks(ptk int64, cursor any) []*socket.FetchThreadsTask {
	tasks := []*socket.FetchThreadsTask{{ParentThreadKey: ptk, ReferenceActivityTimestamp: 9999999999999, Cursor: cursor, SyncGroup: 1}}
	if ptk == requestFolder {
		tasks = append(tasks, &socket.FetchThreadsTask{ParentThreadKey: ptk, ReferenceActivityTimestamp: 9999999999999, SyncGroup: 95})
	}
	return tasks
}

// SyncMarketplace fetches the Marketplace and request folders over the open LightSpeed socket and stores what comes back.
func (s *Session) SyncMarketplace(ctx context.Context) error {
	if err := s.ConnectLS(ctx); err != nil {
		return err
	}
	for _, ptk := range marketplaceFolders {
		_, done, err := s.Turn(ctx, pace.ReadGap)
		if err != nil {
			return err
		}
		err = s.fetchFolder(ctx, ptk)
		done()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) fetchFolder(ctx context.Context, ptk int64) error {
	for _, task := range folderTasks(ptk, s.cli.GetCursor(1)) {
		resp, err := s.cli.ExecuteTasks(ctx, task)
		if err != nil {
			return fmt.Errorf("fetch folder %d (sync group %d): %w", ptk, task.SyncGroup, err)
		}
		s.log.Debug().Int64("folder", ptk).Int("sync_group", task.SyncGroup).Msg("folder fetched")
		s.handleTable(resp)
	}
	return nil
}

// refetchFolder re-reads one folder after a live event announced a new thread, at most once a minute per folder.
func (s *Session) refetchFolder(ptk int64) {
	if last, ok := s.folderAt.Load(ptk); ok && time.Since(last.(time.Time)) < time.Minute {
		return
	}
	s.folderAt.Store(ptk, time.Now())
	if !s.background(func(ctx context.Context) {
		if err := s.fetchFolder(ctx, ptk); err != nil {
			s.log.Debug().Err(err).Msg("folder refetch failed")
		}
	}) {
		s.folderAt.Delete(ptk) // dropped: asked again by the next live event
	}
}

// AcceptRequest accepts a message request: Meta then delivers the encrypted messages it held. An encrypted thread is accepted in
// sync group 95 under its original Facebook thread key (the one stored in thread_key), a plain one in group 1 (mautrix-meta HandleMatrixAcceptMessageRequest).
func (s *Session) AcceptRequest(ctx context.Context, chat store.Chat) error {
	task, err := acceptTask(chat)
	if err != nil {
		return err
	}
	if err = s.ConnectLS(ctx); err != nil {
		return err
	}
	if _, err = s.cli.ExecuteTasks(ctx, task); err != nil {
		return fmt.Errorf("accept request: %w", err)
	}
	return s.DB.SetRequest(chat.ID, false)
}

func acceptTask(chat store.Chat) (*socket.AcceptMessageRequestTask, error) {
	if !chat.Request {
		return nil, errors.New("not a message request: run `msgr sync --once` and check `msgr chats list`")
	}
	if chat.ThreadKey == 0 {
		return nil, errors.New("unknown LightSpeed thread: run `msgr sync --once` first")
	}
	t := &socket.AcceptMessageRequestTask{ThreadKey: chat.ThreadKey, SyncGroup: 1}
	if chat.E2EE {
		t.SyncGroup = 95
	}
	return t, nil
}

// MarkRead tells Meta the chat is read up to its newest message (LightSpeed chats only) and records it locally.
func (s *Session) MarkRead(ctx context.Context, chat store.Chat) error {
	if chat.E2EE {
		return errors.New("marking an encrypted chat as read is not supported yet")
	}
	if chat.ThreadKey == 0 {
		return errors.New("unknown LightSpeed thread: run `msgr sync --once` first")
	}
	if err := s.ConnectLS(ctx); err != nil {
		return err
	}
	at := chat.LastTS
	if at == 0 {
		at = time.Now().UnixMilli()
	}
	if _, err := s.cli.ExecuteTasks(ctx, &socket.ThreadMarkReadTask{ThreadId: chat.ThreadKey, LastReadWatermarkTs: at, SyncGroup: 1}); err != nil {
		return fmt.Errorf("%w: %v", ErrUnconfirmed, err)
	}
	return s.DB.UpsertChat(store.Chat{ID: chat.ID, LastReadTS: at})
}

// sendFileLS uploads a file with the web client's Mercury endpoint and sends it as an attachment (non-encrypted chats).
func (s *Session) sendFileLS(ctx context.Context, chat store.Chat, path, caption, name, mime string) (Sent, string, error) {
	if chat.ThreadKey == 0 {
		return Sent{}, "", errors.New("unknown LightSpeed thread: run `msgr sync --once` first")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Sent{}, "", err
	}
	if mime == "" {
		mime = detectMime(path, data)
	}
	if name == "" {
		name = filepath.Base(path)
	}
	if err = s.ConnectLS(ctx); err != nil {
		return Sent{}, "", err
	}
	if err = s.cli.WaitUntilCanSendMessages(ctx, 15*time.Second); err != nil {
		return Sent{}, "", err
	}
	up, err := s.cli.GetHTTP().SendMercuryUploadRequest(ctx, chat.ThreadKey, &httpclient.MercuryUploadMedia{Filename: name, MimeType: mime, MediaData: data})
	if err != nil {
		return Sent{}, "", fmt.Errorf("upload: %w", err)
	}
	id := up.Payload.RealMetadata.GetFbId()
	if id == 0 {
		return Sent{}, "", errors.New("upload: Meta returned no attachment id")
	}
	sent, err := s.sendTask(ctx, &socket.SendMessageTask{
		ThreadId: chat.ThreadKey, Otid: methods.GenerateEpochID(), Source: table.MESSENGER_INBOX_IN_THREAD, InitiatingSource: table.FACEBOOK_INBOX,
		SendType: table.MEDIA, SyncGroup: 1, Text: caption, AttachmentFBIds: []int64{id},
	})
	kind := "document"
	switch {
	case strings.HasPrefix(mime, "image/"):
		kind = "image"
	case strings.HasPrefix(mime, "video/"):
		kind = "video"
	case strings.HasPrefix(mime, "audio/"):
		kind = "audio"
	}
	return sent, kind, err
}
