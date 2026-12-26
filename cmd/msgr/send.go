package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/mihailmariusiondev/msgr/internal/app"
	"github.com/mihailmariusiondev/msgr/internal/delegate"
	"github.com/mihailmariusiondev/msgr/internal/meta"
)

func sendCmd() *cobra.Command {
	c := &cobra.Command{Use: "send", Short: "Send messages (a preview unless --confirm is given)"}
	var confirm bool
	var req app.Request
	pre := func(e *app.Env, op string) (string, error) {
		if err := e.CheckWritable(); err != nil {
			return "", err
		}
		if err := e.CheckCooldown(); err != nil {
			return "", err
		}
		ch, err := e.ResolveSend(req.To, req.Pick)
		if err != nil {
			return "", err
		}
		enc := "plain"
		if ch.E2EE {
			enc = "end-to-end encrypted"
		}
		return fmt.Sprintf("%s to %s (%s, %s)", op, chatLabel(ch), ch.ID, enc), nil
	}
	do := func(ctx context.Context, e *app.Env, op string) error {
		req.Op = op
		res, viaDaemon, err := dispatch(ctx, e, req)
		if err != nil {
			return err
		}
		if op == "mark_read" {
			if g.json {
				return emit(map[string]any{"read": true, "chat": res.Chat, "via_daemon": viaDaemon})
			}
			fmt.Printf("Marked as read (%s). chat=%s\n", map[bool]string{true: "sync daemon", false: "own connection"}[viaDaemon], res.Chat)
			return nil
		}
		if g.json {
			return emit(map[string]any{"sent": true, "id": res.ID, "chat": res.Chat, "ts": res.TS, "waited": res.Waited, "via_daemon": viaDaemon})
		}
		via := "own connection"
		if viaDaemon {
			via = "sync daemon"
		}
		fmt.Printf("Sent (%s). id=%s chat=%s at %s\n", via, res.ID, res.Chat, res.TS)
		return nil
	}
	exec := func(op, what string) func(*cobra.Command, []string) error {
		return run(false, func(ctx context.Context, e *app.Env) error {
			if g.spacingSet { // a delegated send must pace the way this command asked, not the way the daemon started
				req.Spacing = g.spacing
			}
			desc, err := pre(e, what)
			if err != nil {
				return err
			}
			if !confirm {
				if g.json {
					return emit(map[string]any{"sent": false, "preview": desc, "hint": "add --confirm to send"})
				}
				fmt.Fprintf(os.Stdout, "Preview: %s\nNothing was sent. Add --confirm to send.\n", desc)
				return nil
			}
			if g.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, g.timeout)
				defer cancel()
			}
			return do(ctx, e, op)
		})
	}
	common := func(cmd *cobra.Command) {
		cmd.Flags().StringVar(&req.To, "to", "", "recipient: Facebook id, chat id, or contact/chat name")
		cmd.Flags().IntVar(&req.Pick, "pick", 0, "when --to is ambiguous, pick the Nth match (1-indexed)")
		cmd.Flags().BoolVar(&confirm, "confirm", false, "actually send (without it only a preview is printed)")
		_ = cmd.MarkFlagRequired("to")
	}
	text := &cobra.Command{Use: "text", Short: "Send a text message", Args: cobra.NoArgs, RunE: exec("send_text", "text message")}
	common(text)
	text.Flags().StringVar(&req.Text, "message", "", "message text")
	text.Flags().StringVar(&req.ReplyTo, "reply-to", "", "message id to quote")
	_ = text.MarkFlagRequired("message")

	file := &cobra.Command{Use: "file", Short: "Send a file (image, video, audio or document)", Args: cobra.NoArgs, RunE: exec("send_file", "file")}
	common(file)
	file.Flags().StringVar(&req.File, "file", "", "path to file")
	file.Flags().StringVar(&req.Caption, "caption", "", "caption (images/videos)")
	file.Flags().StringVar(&req.Filename, "filename", "", "display name (default: basename of --file)")
	file.Flags().StringVar(&req.Mime, "mime", "", "override detected mime type")
	file.Flags().StringVar(&req.As, "as", "auto", "force media type (auto|document|audio|image|video; encrypted chats only)")
	file.Flags().StringVar(&req.ReplyTo, "reply-to", "", "message id to quote")
	_ = file.MarkFlagRequired("file")

	react := &cobra.Command{Use: "react <message-id> <emoji>", Short: "React to a message (empty emoji removes the reaction)", Args: cobra.ExactArgs(2)}
	common(react)
	react.RunE = func(cmd *cobra.Command, args []string) error {
		req.MsgID, req.Emoji = args[0], args[1]
		return exec("send_react", "reaction "+args[1]+" on message "+args[0])(cmd, args)
	}
	read := &cobra.Command{Use: "read", Short: "Mark a non-encrypted chat (a Marketplace one, say) as read", Args: cobra.NoArgs, RunE: exec("mark_read", "mark as read")}
	common(read)
	c.AddCommand(text, file, react, read)
	c.AddCommand(sendManageCmds()...)
	return c
}

// dispatch delegates to a running `sync --follow` when there is one, else opens its own short session.
func dispatch(ctx context.Context, e *app.Env, req app.Request) (res app.Result, viaDaemon bool, err error) {
	if err = req.Absolutize(); err != nil { // the daemon runs in its own working directory
		return
	}
	opening := false
	defer func() { // from here on a local failure (a full disk behind stdout, a panic: err is nil then) must not read as "not sent"
		g.wrote = g.wrote || req.Writes() && !opening && (err == nil || exitCode(err) == app.ExitUnconfirmed)
	}()
	raw, derr := delegate.Call(ctx, e.Dir, req.Op, req, g.timeout)
	switch {
	case derr == nil:
		if err = json.Unmarshal(raw, &res); err != nil && req.Writes() {
			err = app.Exit(app.ExitUnconfirmed, "the sync daemon's answer cannot be read: %v", err)
		}
		return res, true, err
	case errors.Is(derr, delegate.ErrNoDaemon):
		opening = true // a panic before Perform has sent nothing
		err = e.WithSession(ctx, g.lockWait, func(s *meta.Session) error {
			opening = false
			var perr error
			res, perr = e.Perform(ctx, s, req)
			return perr
		})
	default:
		err = remoteErr(derr, req.Writes())
	}
	return
}
