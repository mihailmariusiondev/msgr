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

	"github.com/mihailmariusiondev/msgr/internal/store"
)

// marketplaceFolders are the parent thread keys of Marketplace chats: -2 on the seller's account, -12 on the buyer's
// (captured live on 11 Dec 2026, thread type MARKETPLACE = 5). The Messenger page only lists the folders that already hold
// a thread, and the seller's socket is not told about the messages of a new one, so msgr asks for both folders itself.
var marketplaceFolders = []int64{-2, -12}

// SyncMarketplace fetches the Marketplace folders over the open LightSpeed socket and stores what comes back.
func (s *Session) SyncMarketplace(ctx context.Context) error {
	if err := s.ConnectLS(ctx); err != nil {
		return err
	}
	for _, ptk := range marketplaceFolders {
		if err := s.fetchFolder(ctx, ptk); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) fetchFolder(ctx context.Context, ptk int64) error {
	resp, err := s.cli.ExecuteTasks(ctx, &socket.FetchThreadsTask{
		ParentThreadKey: ptk, ReferenceActivityTimestamp: 9999999999999, Cursor: s.cli.GetCursor(1), SyncGroup: 1,
	})
	if err != nil {
		return fmt.Errorf("fetch Marketplace folder %d: %w", ptk, err)
	}
	s.log.Debug().Int64("folder", ptk).Msg("Marketplace folder fetched")
	s.handleTable(resp)
	return nil
}

// refetchFolder re-reads one folder after a live event announced a new thread, at most once a minute per folder.
func (s *Session) refetchFolder(ptk int64) {
	if last, ok := s.folderAt.Load(ptk); ok && time.Since(last.(time.Time)) < time.Minute {
		return
	}
	s.folderAt.Store(ptk, time.Now())
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.fetchFolder(ctx, ptk); err != nil {
			s.log.Debug().Err(err).Msg("folder refetch failed")
		}
	}()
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
