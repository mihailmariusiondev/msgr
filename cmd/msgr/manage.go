package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mihailmariusiondev/msgr/internal/app"
	"github.com/mihailmariusiondev/msgr/internal/store"
)

// write is one chat-management write. Like a send it is a preview until --confirm, runs through a running `sync --follow`
// when there is one, and is paced with the sends. describe sees the chat --to / the argument resolved and builds the preview line.
type write struct {
	op       string
	confirm  bool
	req      app.Request
	describe func(e *app.Env, c store.Chat) (string, error)
	done     string // what the result line says: "Muted", "Deleted"...
}

func (w *write) run(cmd *cobra.Command, args []string) error {
	return run(false, func(ctx context.Context, e *app.Env) error {
		if err := e.CheckWritable(); err != nil {
			return err
		}
		if err := e.CheckCooldown(); err != nil {
			return err
		}
		if g.spacingSet {
			w.req.Spacing = g.spacing
		}
		ch, err := e.ResolveSend(w.req.To, w.req.Pick)
		if err != nil {
			return err
		}
		desc, err := w.describe(e, ch)
		if err != nil {
			return err
		}
		if !w.confirm {
			if g.json {
				return emit(map[string]any{"done": false, "preview": desc, "hint": "add --confirm to do it"})
			}
			fmt.Fprintf(os.Stdout, "Preview: %s\nNothing was changed. Add --confirm to do it.\n", desc)
			return nil
		}
		if g.timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, g.timeout)
			defer cancel()
		}
		w.req.Op, w.req.To, w.req.Pick = w.op, ch.ID, 0 // the daemon must act on the chat just checked, not re-resolve a name
		res, viaDaemon, err := dispatch(ctx, e, w.req)
		if err != nil {
			return err
		}
		if g.json {
			return emit(map[string]any{"done": true, "op": w.op, "chat": res.Chat, "id": res.ID, "via_daemon": viaDaemon})
		}
		fmt.Printf("%s (%s). chat=%s\n", w.done, map[bool]string{true: "sync daemon", false: "own connection"}[viaDaemon], res.Chat)
		return nil
	})(cmd, args)
}

func (w *write) flags(cmd *cobra.Command) {
	cmd.Flags().IntVar(&w.req.Pick, "pick", 0, "when the name is ambiguous, pick the Nth match (1-indexed)")
	cmd.Flags().BoolVar(&w.confirm, "confirm", false, "actually do it (without it only a preview is printed)")
}

func label(c store.Chat) string { return fmt.Sprintf("%s (%s)", chatLabel(c), c.ID) }

// onChat builds a `<verb> <chat>` command: the chat is the one argument.
func onChat(use, short, op, done string, describe func(e *app.Env, c store.Chat) (string, error), extra func(*cobra.Command, *write)) *cobra.Command {
	w := &write{op: op, done: done, describe: describe}
	c := &cobra.Command{Use: use + " <chat>", Short: short + " (a preview unless --confirm)", Args: cobra.ExactArgs(1)}
	c.RunE = func(cmd *cobra.Command, args []string) error { w.req.To = args[0]; return w.run(cmd, args) }
	w.flags(c)
	if extra != nil {
		extra(c, w)
	}
	return c
}

func needKind(c store.Chat, what string, ok bool) error {
	if !ok {
		return app.Exit(app.ExitUsage, "%s is %s, not %s", label(c), c.Kind, what)
	}
	return nil
}

// msgWrite is `send edit|unsend|remove <message-id> --to <chat>`.
func msgWrite(use, short, op, done string, text bool) *cobra.Command {
	w := &write{op: op, done: done}
	w.describe = func(e *app.Env, c store.Chat) (string, error) {
		m, err := e.DB.GetMessage(w.req.MsgID, c.ID)
		if err != nil {
			return "", app.Exit(app.ExitNoChat, "message %s not found in chat %s (run `msgr sync --once`)", w.req.MsgID, c.ID)
		}
		if op == "send_remove" && c.E2EE {
			return "", app.Exit(app.ExitNotBuilt, "removing a message for yourself is not supported in encrypted chats (`send unsend` takes your own back for everyone)")
		}
		what := short
		if text {
			what += fmt.Sprintf(" to %q", w.req.Text)
		}
		if op != "send_remove" && !m.FromMe {
			return "", app.Exit(app.ExitUsage, "message %s is not yours: only your own messages can be edited or unsent", m.ID)
		}
		return fmt.Sprintf("%s: message %s %q in %s", what, m.ID, clip(bodyOf(m), 60), label(c)), nil
	}
	c := &cobra.Command{Use: use + " <message-id>", Short: short + " (a preview unless --confirm)", Args: cobra.ExactArgs(1)}
	c.RunE = func(cmd *cobra.Command, args []string) error { w.req.MsgID = args[0]; return w.run(cmd, args) }
	c.Flags().StringVar(&w.req.To, "to", "", "the chat: id or exact name")
	_ = c.MarkFlagRequired("to")
	w.flags(c)
	if text {
		c.Flags().StringVar(&w.req.Text, "message", "", "the new text")
		_ = c.MarkFlagRequired("message")
	}
	return c
}

func chatManageCmds() []*cobra.Command {
	mute := onChat("mute", "Mute a chat", "mute", "Muted", nil,
		func(cmd *cobra.Command, w *write) {
			w.describe = func(e *app.Env, c store.Chat) (string, error) {
				d, err := app.ParseUntil(w.req.Until)
				if err != nil {
					return "", err
				}
				if c.E2EE {
					return "", app.ErrMuteEncrypted
				}
				if d == 0 { // off, OFF, 0
					return "", app.Exit(app.ExitUsage, "use `msgr chats unmute` to turn notifications back on")
				}
				return fmt.Sprintf("mute %s for %s", label(c), w.req.Until), nil
			}
			cmd.Flags().StringVar(&w.req.Until, "for", "forever", "how long: a duration (15m, 8h, 24h, 168h) or forever")
		})
	unmute := onChat("unmute", "Turn a chat's notifications back on", "mute", "Unmuted", func(e *app.Env, c store.Chat) (string, error) {
		if c.E2EE {
			return "", app.ErrMuteEncrypted
		}
		return "unmute " + label(c), nil
	}, func(cmd *cobra.Command, w *write) { w.req.Until = "off" })
	del := onChat("delete", "Delete a chat from this account (a group is left first; the others keep it)", "chat_delete", "Deleted", func(e *app.Env, c store.Chat) (string, error) {
		if c.Kind == "marketplace" {
			return "", app.Exit(app.ExitUsage, "%s is a Marketplace chat: Messenger only archives those", label(c))
		}
		return "delete the whole chat " + label(c) + " (messages gone from this account; irreversible)", nil
	}, nil)
	var after string
	dis := onChat("disappear", "Set the disappearing-message timer of an encrypted one-to-one chat", "disappear", "Timer set", nil,
		func(cmd *cobra.Command, w *write) {
			w.describe = func(e *app.Env, c store.Chat) (string, error) {
				if err := needKind(c, "an encrypted one-to-one chat", c.Kind == "dm" && c.E2EE); err != nil {
					return "", err
				}
				d, err := app.ParseUntil(after)
				if err != nil {
					return "", err
				}
				if d < 0 {
					return "", app.Exit(app.ExitUsage, "messages cannot disappear after forever: `--after off` keeps them")
				}
				w.req.Until = after
				if d == 0 {
					return "messages in " + label(c) + " stop disappearing", nil
				}
				return fmt.Sprintf("messages in %s disappear after %s", label(c), after), nil
			}
			cmd.Flags().StringVar(&after, "after", "", "off, or a duration such as 24h or 168h")
			_ = cmd.MarkFlagRequired("after")
		})
	return []*cobra.Command{mute, unmute, del, dis}
}

func locationCmd() *cobra.Command {
	w := &write{op: "send_location", done: "Location sent"}
	w.describe = func(e *app.Env, c store.Chat) (string, error) {
		if !c.E2EE {
			return "", app.Exit(app.ExitUsage, "sharing a location is supported in encrypted chats only; %s is not", label(c))
		}
		if !(w.req.Lat >= -90 && w.req.Lat <= 90 && w.req.Lng >= -180 && w.req.Lng <= 180) { // as written, NaN is refused too
			return "", app.Exit(app.ExitUsage, "latitude %v / longitude %v is not a place on Earth", w.req.Lat, w.req.Lng)
		}
		return fmt.Sprintf("share the point %v,%v %q with %s", w.req.Lat, w.req.Lng, w.req.Text, label(c)), nil
	}
	c := &cobra.Command{Use: "location", Short: "Share a map point in an encrypted chat (a preview unless --confirm)", Args: cobra.NoArgs}
	c.RunE = func(cmd *cobra.Command, args []string) error { return w.run(cmd, args) }
	c.Flags().StringVar(&w.req.To, "to", "", "the chat: id or exact name")
	c.Flags().Float64Var(&w.req.Lat, "lat", 0, "latitude, -90 to 90")
	c.Flags().Float64Var(&w.req.Lng, "lng", 0, "longitude, -180 to 180")
	c.Flags().StringVar(&w.req.Text, "name", "", "optional place name")
	_ = c.MarkFlagRequired("to")
	_ = c.MarkFlagRequired("lat")
	_ = c.MarkFlagRequired("lng")
	w.flags(c)
	return c
}

func sendManageCmds() []*cobra.Command {
	return []*cobra.Command{
		locationCmd(),
		msgWrite("edit", "Edit one of your own text messages", "send_edit", "Edited", true),
		msgWrite("unsend", "Unsend one of your own messages for everyone", "send_unsend", "Unsent", false),
		msgWrite("remove", "Remove a message for you only (plain chats)", "send_remove", "Removed", false),
	}
}

func groupManageCmds() []*cobra.Command {
	var out []*cobra.Command
	members := func(cmd *cobra.Command, w *write) {
		cmd.Flags().StringArrayVar(&w.req.Members, "member", nil, "Facebook id or exact chat name of a person (repeat)")
		_ = cmd.MarkFlagRequired("member")
	}
	inGroup := func(verb string) func(e *app.Env, c store.Chat) (string, error) {
		return func(e *app.Env, c store.Chat) (string, error) {
			return verb + " " + label(c), needKind(c, "a group", c.Kind == "group")
		}
	}
	rename := onChat("rename", "Rename a group", "group_rename", "Renamed", nil, func(cmd *cobra.Command, w *write) {
		w.describe = func(e *app.Env, c store.Chat) (string, error) {
			if n := len([]rune(w.req.Name)); n == 0 || n > 25 {
				return "", app.Exit(app.ExitUsage, "a group name needs 1 to 25 characters")
			}
			return fmt.Sprintf("rename %s to %q", label(c), w.req.Name), needKind(c, "a group", c.Kind == "group")
		}
		cmd.Flags().StringVar(&w.req.Name, "name", "", "the new name (25 characters at most)")
		_ = cmd.MarkFlagRequired("name")
	})
	for _, v := range []struct{ use, short, op, done string }{
		{"add", "Add people to a group", "group_add", "Added"}, {"remove", "Remove people from a group", "group_remove", "Removed"}} {
		out = append(out, onChat(v.use, v.short, v.op, v.done, nil, func(cmd *cobra.Command, w *write) {
			w.describe = func(e *app.Env, c store.Chat) (string, error) {
				ids, err := e.PersonIDs(w.req.Members)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("%s %s: %s", v.use, label(c), strings.Join(ids, ", ")), needKind(c, "a group", c.Kind == "group")
			}
			members(cmd, w)
		}))
	}
	leave := onChat("leave", "Leave a group (the chat stays listed until `chats delete`)", "group_leave", "Left", inGroup("leave"), nil)
	admin := onChat("admin", "Make someone a group admin, or take it away with --revoke", "group_admin", "Admin changed", nil, func(cmd *cobra.Command, w *write) {
		w.describe = func(e *app.Env, c store.Chat) (string, error) {
			ids, err := e.PersonIDs(w.req.Members)
			if err != nil {
				return "", err
			}
			if len(ids) != 1 {
				return "", app.Exit(app.ExitUsage, "give exactly one --member")
			}
			verb := "make admin of"
			if w.req.Revoke {
				verb = "take admin away in"
			}
			return fmt.Sprintf("%s %s: %s", verb, label(c), ids[0]), needKind(c, "a group", c.Kind == "group")
		}
		members(cmd, w)
		cmd.Flags().BoolVar(&w.req.Revoke, "revoke", false, "take admin away instead")
	})
	return append(out, rename, leave, admin)
}

func blockCmds() []*cobra.Command {
	var out []*cobra.Command
	for _, v := range []struct {
		use, short, done string
		revoke           bool
	}{{"block", "Block a person on Messenger", "Blocked", false}, {"unblock", "Unblock a person", "Unblocked", true}} {
		c := &cobra.Command{Use: v.use + " <person>", Short: v.short + " (a preview unless --confirm)", Args: cobra.ExactArgs(1)}
		w := &write{op: "block", done: v.done}
		w.req.Revoke = v.revoke
		w.describe = func(e *app.Env, ch store.Chat) (string, error) {
			if ch.Kind == "group" || ch.Kind == "marketplace" {
				return "", app.Exit(app.ExitUsage, "%s is a %s chat, not a person", label(ch), ch.Kind)
			}
			g.settle = fmt.Sprintf("`msgr --json contacts lookup %q` and read `blocked` on the row with id %s (the key is there only when it is true)", chatLabel(ch), ch.ID)
			return v.use + " " + label(ch), nil
		}
		c.RunE = func(cmd *cobra.Command, args []string) error { w.req.To = args[0]; return w.run(cmd, args) }
		w.flags(c)
		out = append(out, c)
	}
	return out
}
