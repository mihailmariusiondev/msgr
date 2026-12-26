package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mihailmariusiondev/msgr/internal/app"
	"github.com/mihailmariusiondev/msgr/internal/delegate"
	"github.com/mihailmariusiondev/msgr/internal/meta"
	"github.com/mihailmariusiondev/msgr/internal/store"
)

type chatOut struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	E2EE     bool   `json:"e2ee"`
	LastTS   int64  `json:"last_ts"`
	Unread   int    `json:"unread"`
	Snippet  string `json:"snippet"`
	JID      string `json:"jid,omitempty"`
	ThreadID int64  `json:"thread_key,omitempty"`
	Listing  string `json:"listing_title,omitempty"` // Marketplace chats: the listing the chat is about
	Request  bool   `json:"request,omitempty"`       // a message request: not accepted yet, so Meta holds its encrypted messages
	Muted    bool   `json:"muted,omitempty"`         // notifications are off (until unmuted, or until MutedUntil)
	MutedTo  int64  `json:"muted_until,omitempty"`   // unix ms the mute ends; -1 = until unmuted
}

func chatJSON(c store.Chat) chatOut {
	return chatOut{c.ID, chatLabel(c), c.Kind, c.E2EE, c.LastTS, c.Unread, c.Snippet, c.JID, c.ThreadKey, listingTitle(c), c.Request, muted(c), c.MutedUntil}
}

// muted: a stored deadline in the past means the mute already ended.
func muted(c store.Chat) bool { return c.MutedUntil == -1 || c.MutedUntil > time.Now().UnixMilli() }

// listingTitle is the listing of a Marketplace chat. Meta names the thread "<buyer> · <listing title>"; no price or listing id comes with it.
func listingTitle(c store.Chat) string {
	if c.Kind != "marketplace" {
		return ""
	}
	if _, t, ok := strings.Cut(c.Name, " · "); ok {
		return t
	}
	return c.Name
}

type msgOut struct {
	Chat      string `json:"chat"`
	ID        string `json:"id"`
	Sender    string `json:"sender"`
	SenderID  string `json:"sender_id"`
	TS        int64  `json:"ts"`
	Time      string `json:"time"`
	FromMe    bool   `json:"from_me"`
	Kind      string `json:"kind"`
	Body      string `json:"body"`
	Reactions string `json:"reactions,omitempty"`
	ReplyTo   string `json:"reply_to,omitempty"`
	Transport string `json:"transport"`
	Media     any    `json:"media,omitempty"`
}

func msgJSON(e *app.Env, m store.Message) msgOut {
	o := msgOut{m.ChatID, m.ID, who(e, m), m.SenderID, m.TS, time.UnixMilli(m.TS).Format(time.RFC3339), m.FromMe, m.Kind, m.Body, m.Reactions, m.ReplyTo, m.Transport, nil}
	if m.MediaJSON != "" {
		var med meta.Media
		if json.Unmarshal([]byte(m.MediaJSON), &med) == nil {
			med.Transport = ""
			o.Media = med
		}
	}
	return o
}

func chatsCmd() *cobra.Command {
	c := &cobra.Command{Use: "chats", Short: "List and inspect chats (from the local store)"}
	var limit int
	var unread, requests bool
	var query string
	list := &cobra.Command{
		Use: "list", Short: "List chats, newest first (message requests included, marked)", Args: cobra.NoArgs,
		RunE: reads(func(ctx context.Context, e *app.Env) error {
			chats, err := e.DB.ListChats(query, unread, requests, oneMore(limit))
			if err != nil {
				return err
			}
			chats, cut := limited(chats, limit)
			if g.json {
				out := make([]chatOut, 0, len(chats))
				for _, c := range chats {
					out = append(out, chatJSON(c))
				}
				return emitList(out, cut)
			}
			rows := [][]string{}
			for _, c := range chats {
				enc := ""
				if c.E2EE {
					enc = "e2ee"
				}
				kind := c.Kind
				if c.Request {
					kind += " request"
				}
				rows = append(rows, []string{c.ID, clip(chatLabel(c), 28), kind, enc, ts(c.LastTS), strconv.Itoa(c.Unread), clip(c.Snippet, 40)})
			}
			table(os.Stdout, []string{"ID", "NAME", "KIND", "ENC", "LAST", "UNREAD", "SNIPPET"}, rows)
			noteCut(cut)
			return nil
		}),
	}
	list.Flags().IntVar(&limit, "limit", 50, "limit")
	list.Flags().BoolVar(&unread, "unread", false, "show only chats with unread messages")
	list.Flags().BoolVar(&requests, "requests", false, "show only message requests (not accepted yet; see `chats accept`)")
	list.Flags().StringVar(&query, "query", "", "search chat names")
	var pick, nmsgs int
	show := &cobra.Command{Use: "show <chat>", Short: "Show one chat (id, name or part of the name) and its latest messages", Args: cobra.ExactArgs(1)}
	show.RunE = func(cmd *cobra.Command, args []string) error {
		return reads(func(ctx context.Context, e *app.Env) error {
			c, _, err := e.DB.ResolveChat(args[0], pick, false)
			switch {
			case errors.Is(err, store.ErrAmbiguous):
				_, rerr := e.Resolve(args[0], pick)
				return rerr
			case errors.Is(err, sql.ErrNoRows):
				return app.Exit(app.ExitNoChat, "no chat matches %q in the local store (run `msgr sync --once`)", args[0])
			case err != nil:
				return err
			}
			return showChat(e, c, nmsgs)
		})(cmd, args)
	}
	show.Flags().IntVar(&pick, "pick", 0, "when the name is ambiguous, pick the Nth match (1-indexed)")
	show.Flags().IntVar(&nmsgs, "messages", 5, "how many latest messages to include")
	c.AddCommand(list, show, acceptCmd())
	c.AddCommand(chatManageCmds()...)
	return c
}

func showChat(e *app.Env, c store.Chat, n int) error {
	var msgs []store.Message
	if n > 0 { // the store reads a limit <= 0 as its default of 50
		var err error
		if msgs, err = e.DB.ListMessages(store.MessageFilter{Chat: c.ID, Limit: n}); err != nil {
			return err
		}
	}
	if g.json {
		out := []msgOut{}
		for _, m := range msgs {
			out = append(out, msgJSON(e, m))
		}
		return emit(map[string]any{"chat": chatJSON(c), "messages": out})
	}
	fmt.Printf("ID:        %s\nName:      %s\nKind:      %s\nEncrypted: %v\nJID:       %s\nLast:      %s\nUnread:    %d\n", c.ID, chatLabel(c), c.Kind, c.E2EE, c.JID, ts(c.LastTS), c.Unread)
	if l := listingTitle(c); l != "" {
		fmt.Printf("Listing:   %s\n", l)
	}
	if muted(c) {
		if c.MutedUntil == -1 {
			fmt.Println("Muted:     until unmuted")
		} else {
			fmt.Printf("Muted:     until %s\n", ts(c.MutedUntil))
		}
	}
	if c.Request {
		fmt.Println("Request:   yes, not accepted: Meta holds its encrypted messages (`msgr chats accept`)")
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		fmt.Printf("  %s  %s: %s\n", ts(m.TS), who(e, m), clip(bodyOf(m), 100))
	}
	return nil
}

func messagesCmd() *cobra.Command {
	c := &cobra.Command{Use: "messages", Short: "List, search and show messages (from the local store)"}
	var chat, after, before string
	var limit, pick int
	var asc, fromMe, fromThem bool
	filter := func(e *app.Env) (store.MessageFilter, error) {
		if limit <= 0 {
			limit = 50 // what the store falls back to
		}
		f := store.MessageFilter{Limit: oneMore(limit), Asc: asc, FromMe: fromMe, FromThem: fromThem}
		if chat != "" {
			ch, err := e.Resolve(chat, pick)
			if err != nil {
				return f, err
			}
			f.Chat = ch.ID
		}
		var err error
		if f.After, err = parseTime(after); err != nil {
			return f, app.Exit(app.ExitUsage, "--after: %v", err)
		}
		if f.Before, err = parseTime(before); err != nil {
			return f, app.Exit(app.ExitUsage, "--before: %v", err)
		}
		return f, nil
	}
	render := func(e *app.Env, msgs []store.Message) error {
		msgs, cut := limited(msgs, limit)
		if g.json {
			out := []msgOut{}
			for _, m := range msgs {
				out = append(out, msgJSON(e, m))
			}
			return emitList(out, cut)
		}
		rows := [][]string{}
		for _, m := range msgs {
			body := clip(bodyOf(m), 70)
			if m.Reactions != "" {
				body += "  " + m.Reactions
			}
			rows = append(rows, []string{ts(m.TS), m.ChatID, clip(who(e, m), 18), m.ID, body})
		}
		table(os.Stdout, []string{"TIME", "CHAT", "FROM", "ID", "TEXT"}, rows)
		noteCut(cut)
		return nil
	}
	list := &cobra.Command{
		Use: "list", Short: "List messages", Args: cobra.NoArgs,
		RunE: reads(func(ctx context.Context, e *app.Env) error {
			f, err := filter(e)
			if err != nil {
				return err
			}
			msgs, err := e.DB.ListMessages(f)
			if err != nil {
				return err
			}
			return render(e, msgs)
		}),
	}
	search := &cobra.Command{
		Use: "search <query>", Short: "Full-text search (SQLite FTS5)", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return reads(func(ctx context.Context, e *app.Env) error {
				f, err := filter(e)
				if err != nil {
					return err
				}
				msgs, err := e.DB.SearchMessages(strings.Join(args, " "), f)
				if err != nil {
					return err
				}
				return render(e, msgs)
			})(cmd, args)
		},
	}
	var showChatFlag string
	show := &cobra.Command{
		Use: "show <id>", Short: "Show one message", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return reads(func(ctx context.Context, e *app.Env) error {
				chatID := ""
				if showChatFlag != "" {
					ch, err := e.Resolve(showChatFlag, pick)
					if err != nil {
						return err
					}
					chatID = ch.ID
				}
				m, err := e.DB.GetMessage(args[0], chatID)
				if err != nil {
					return app.Exit(app.ExitNoChat, "message %s not found in the local store", args[0])
				}
				if g.json {
					return emit(msgJSON(e, m))
				}
				o := msgJSON(e, m)
				fmt.Printf("ID:        %s\nChat:      %s\nFrom:      %s (%s)\nTime:      %s\nKind:      %s\nTransport: %s\nReply to:  %s\nReactions: %s\nText:      %s\n", o.ID, o.Chat, o.Sender, o.SenderID, o.Time, o.Kind, o.Transport, o.ReplyTo, o.Reactions, o.Body)
				if o.Media != nil {
					b, _ := json.Marshal(o.Media)
					fmt.Printf("Media:     %s\n", b)
				}
				return nil
			})(cmd, args)
		},
	}
	show.Flags().StringVar(&showChatFlag, "chat", "", "chat id or name (when ids could clash)")
	show.Flags().IntVar(&pick, "pick", 0, "when --chat is ambiguous, pick the Nth match (1-indexed)")
	for _, cmd := range []*cobra.Command{list, search} {
		cmd.Flags().StringVar(&chat, "chat", "", "filter by chat id or name")
		cmd.Flags().StringVar(&after, "after", "", "only messages after time (RFC3339 or YYYY-MM-DD)")
		cmd.Flags().StringVar(&before, "before", "", "only messages before time (RFC3339 or YYYY-MM-DD)")
		cmd.Flags().IntVar(&limit, "limit", 50, "max number of messages to return")
		cmd.Flags().IntVar(&pick, "pick", 0, "when --chat is ambiguous, pick the Nth match (1-indexed)")
	}
	list.Flags().BoolVar(&asc, "asc", false, "show oldest messages first (default: newest first)")
	list.Flags().BoolVar(&fromMe, "from-me", false, "only messages sent by me")
	list.Flags().BoolVar(&fromThem, "from-them", false, "only messages received")
	c.AddCommand(list, search, show)
	return c
}

func parseTime(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.UnixMilli(), nil
		}
	}
	return 0, fmt.Errorf("%q is not RFC3339 or YYYY-MM-DD", s)
}

func contactsCmd() *cobra.Command {
	c := &cobra.Command{Use: "contacts", Short: "Search people (stored, or live with lookup); block or unblock them"}
	var limit int
	search := &cobra.Command{
		Use: "search <query>", Short: "Search contacts by name, username or id", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return run(true, func(ctx context.Context, e *app.Env) error {
				cs, err := e.DB.SearchContacts(strings.Join(args, " "), oneMore(limit))
				if err != nil {
					return err
				}
				cs, cut := limited(cs, limit)
				if g.json {
					out := []map[string]string{}
					for _, c := range cs {
						out = append(out, map[string]string{"id": c.ID, "name": c.Name, "username": c.Username})
					}
					return emitList(out, cut)
				}
				rows := [][]string{}
				for _, c := range cs {
					rows = append(rows, []string{c.ID, c.Name, c.Username})
				}
				table(os.Stdout, []string{"ID", "NAME", "USERNAME"}, rows)
				noteCut(cut)
				return nil
			})(cmd, args)
		},
	}
	search.Flags().IntVar(&limit, "limit", 50, "limit results")
	lookup := &cobra.Command{Use: "lookup <query>", Short: "Ask Meta's people search (the To: box of a new message) for people, groups and pages", Args: cobra.MinimumNArgs(1)}
	lookup.RunE = func(cmd *cobra.Command, args []string) error {
		return run(true, func(ctx context.Context, e *app.Env) error {
			if err := e.CheckWritable(); err != nil { // the names it returns are stored
				return err
			}
			res, _, err := dispatch(ctx, e, app.Request{Op: "search", Text: strings.Join(args, " ")})
			if err != nil {
				return err
			}
			if g.json {
				if res.People == nil {
					res.People = []meta.Person{}
				}
				return emitList(res.People, nil) // Meta does not say whether it has more matches
			}
			rows := [][]string{}
			for _, p := range res.People {
				rows = append(rows, []string{p.ID, p.Name, p.Kind, strconv.FormatBool(p.CanDM), clip(p.Context, 40)})
			}
			table(os.Stdout, []string{"ID", "NAME", "KIND", "CAN MESSAGE", "CONTEXT"}, rows)
			fmt.Println("Meta does not say whether more people match: a fuller name narrows the search")
			return nil
		})(cmd, args)
	}
	c.AddCommand(search, lookup)
	c.AddCommand(blockCmds()...)
	return c
}

func mediaCmd() *cobra.Command {
	c := &cobra.Command{Use: "media", Short: "Download attachments"}
	var chat, output string
	var pick, part int
	dl := &cobra.Command{
		Use: "download <message-id>", Short: "Download the file of a message", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return run(true, func(ctx context.Context, e *app.Env) error {
				if err := e.CheckWritable(); err != nil { // the file lands on disk and the session state is saved
					return err
				}
				m, err := e.DB.GetMessage(args[0], "")
				if chat != "" {
					ch, rerr := e.Resolve(chat, pick)
					if rerr != nil {
						return rerr
					}
					m, err = e.DB.GetMessage(args[0], ch.ID)
				}
				if err != nil {
					return app.Exit(app.ExitNoChat, "message %s not found in the local store", args[0])
				}
				if _, _, err := meta.FileOf(m, part); err != nil {
					return app.Exit(app.ExitFailed, "%v", err)
				}
				req := app.Request{Op: "download", To: m.ChatID, MsgID: m.ID, Output: output, Part: part}
				if err := req.Absolutize(); err != nil { // the daemon runs in its own working directory
					return err
				}
				var res app.Result
				raw, derr := delegate.Call(ctx, e.Dir, "download", req, g.timeout)
				switch {
				case derr == nil:
					err = json.Unmarshal(raw, &res)
				case errors.Is(derr, delegate.ErrNoDaemon):
					err = e.WithSession(ctx, g.lockWait, func(s *meta.Session) error {
						var perr error
						res, perr = e.Perform(ctx, s, req)
						return perr
					})
				default:
					err = remoteErr(derr, false)
				}
				if err != nil {
					return err
				}
				if g.json {
					return emit(res)
				}
				fmt.Printf("Saved %d bytes to %s\n", res.Bytes, res.Path)
				if res.Files > 1 {
					fmt.Printf("File %d of %d: --part N downloads another\n", part, res.Files)
				}
				return nil
			})(cmd, args)
		},
	}
	dl.Flags().StringVar(&chat, "chat", "", "chat id or name")
	dl.Flags().IntVar(&pick, "pick", 0, "when --chat is ambiguous, pick the Nth match")
	dl.Flags().IntVar(&part, "part", 1, "which file, when the message has several")
	dl.Flags().StringVar(&output, "output", "", "output file or directory (default: <store>/media)")
	c.AddCommand(dl)
	return c
}

// remoteErr turns a delegate failure into an exit error. A send whose answer never came may be on the wire: exit 6.
func remoteErr(err error, send bool) error {
	var r *delegate.Remote
	switch {
	case errors.As(err, &r):
		return &app.ExitError{Code: r.Code, Err: errors.New(r.Msg), Reason: r.Reason}
	case send && errors.Is(err, delegate.ErrNoAnswer):
		return &app.ExitError{Code: app.ExitUnconfirmed, Err: err}
	}
	return err
}
