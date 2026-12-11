package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mihailmariusiondev/msgr/internal/app"
)

func groupCmd() *cobra.Command {
	c := &cobra.Command{Use: "group", Short: "Create end-to-end encrypted groups (a preview unless --confirm is given)"}
	var confirm bool
	var req app.Request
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
			desc := fmt.Sprintf("group %q with %s (end-to-end encrypted)", req.Name, strings.Join(ids, ", "))
			if !confirm {
				if g.json {
					return emit(map[string]any{"created": false, "preview": desc, "hint": "add --confirm to create"})
				}
				fmt.Fprintf(os.Stdout, "Preview: %s\nNothing was created. Add --confirm to create it.\n", desc)
				return nil
			}
			if g.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, g.timeout)
				defer cancel()
			}
			req.Op = "create_group"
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
	create.Flags().BoolVar(&confirm, "confirm", false, "actually create it (without it only a preview is printed)")
	_ = create.MarkFlagRequired("name")
	c.AddCommand(create)
	return c
}
