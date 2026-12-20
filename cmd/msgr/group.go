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

func groupCmd() *cobra.Command {
	c := &cobra.Command{Use: "group", Short: "Create and manage groups (writes are a preview unless --confirm is given)"}
	var confirm bool
	var req app.Request
	var plain bool
	create := &cobra.Command{Use: "create", Short: "Create an encrypted group (Messenger's web client only makes plain ones)", Args: cobra.NoArgs,
		RunE: run(false, func(ctx context.Context, e *app.Env) error {
			if err := e.CheckWritable(); err != nil {
				return err
			}
			if err := e.CheckCooldown(); err != nil {
				return err
			}
			if g.spacingSet {
				req.Spacing = g.spacing
			}
			ids, err := e.GroupMembers(req)
			if err != nil {
				return err
			}
			enc := "end-to-end encrypted"
			if plain {
				enc = "plain, not encrypted"
			}
			desc := fmt.Sprintf("group %q with %s (%s)", req.Name, strings.Join(ids, ", "), enc)
			var warn string
			if st := e.StrangerMembers(ids); len(st) > 0 {
				warn = fmt.Sprintf("No chat with %s is stored here. A member with no relation to you gets the group as a message request (Requests in Messenger, maybe under Spam) and never receives its encrypted messages until they accept it; `msgr chats accept` does that for the account it runs on.", strings.Join(st, ", "))
			}
			if !confirm {
				if g.json {
					out := map[string]any{"created": false, "preview": desc, "hint": "add --confirm to create"}
					if warn != "" {
						out["warning"] = warn
					}
					return emit(out)
				}
				fmt.Fprintf(os.Stdout, "Preview: %s\n", desc)
				if warn != "" {
					fmt.Fprintf(os.Stdout, "Warning: %s\n", warn)
				}
				fmt.Fprintln(os.Stdout, "Nothing was created. Add --confirm to create it.")
				return nil
			}
			if g.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, g.timeout)
				defer cancel()
			}
			req.Op, req.Plain = "create_group", plain
			res, viaDaemon, err := dispatch(ctx, e, req)
			if err != nil {
				return err
			}
			if g.json {
				return emit(map[string]any{"created": true, "chat": res.Chat, "name": req.Name, "via_daemon": viaDaemon})
			}
			fmt.Printf("Created group %q, chat id %s. Send to it with --to %s.\n", req.Name, res.Chat, res.Chat)
			return nil
		}),
	}
	create.Flags().StringVar(&req.Name, "name", "", "group name (25 characters at most)")
	create.Flags().StringArrayVar(&req.Members, "member", nil, "Facebook id or exact chat name of a person to add (repeat; you are added implicitly)")
	create.Flags().BoolVar(&plain, "plain", false, "a plain group like the web client makes (readable by Meta, supports polls and the LightSpeed-only features), not end-to-end encrypted")
	create.Flags().BoolVar(&confirm, "confirm", false, "actually create it (without it only a preview is printed)")
	_ = create.MarkFlagRequired("name")
	var pick int
	info := &cobra.Command{Use: "info <chat>", Short: "Name and members of a group (an encrypted group is read live from Meta)", Args: cobra.ExactArgs(1)}
	info.RunE = func(cmd *cobra.Command, args []string) error {
		return run(false, func(ctx context.Context, e *app.Env) error {
			if err := e.CheckWritable(); err != nil { // the member list is stored
				return err
			}
			ch, err := e.Resolve(args[0], pick)
			if err != nil {
				return err
			}
			if ch.Kind != "group" {
				return app.Exit(app.ExitUsage, "%s (%s) is %s, not a group", chatLabel(ch), ch.ID, ch.Kind)
			}
			res, _, err := dispatch(ctx, e, app.Request{Op: "group_info", To: ch.ID})
			if err != nil {
				return err
			}
			name := ch.Name
			if fresh, err := e.DB.GetChat(ch.ID); err == nil && fresh.Name != "" {
				name = fresh.Name
			}
			if g.json {
				out := []map[string]any{}
				for _, m := range res.Members {
					out = append(out, map[string]any{"id": m.ID, "name": memberName(e, m), "admin": m.Admin})
				}
				return emit(map[string]any{"chat": ch.ID, "name": name, "e2ee": ch.E2EE, "members": out})
			}
			fmt.Printf("%s (%s)%s\n", name, ch.ID, map[bool]string{true: ", end-to-end encrypted", false: ""}[ch.E2EE])
			for _, m := range res.Members {
				fmt.Printf("  %s  %s%s\n", m.ID, memberName(e, m), map[bool]string{true: "  (admin)", false: ""}[m.Admin])
			}
			return nil
		})(cmd, args)
	}
	info.Flags().IntVar(&pick, "pick", 0, "when the name is ambiguous, pick the Nth match (1-indexed)")
	c.AddCommand(create, info)
	c.AddCommand(groupManageCmds()...)
	return c
}

func memberName(e *app.Env, m store.Member) string {
	if m.Name != "" {
		return m.Name
	}
	return e.DB.ContactName(m.ID)
}
