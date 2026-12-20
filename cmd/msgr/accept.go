package main

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/mihailmariusiondev/msgr/internal/app"
)

// acceptCmd is `chats accept`: the one write under `chats`, so it is a preview unless --confirm, like every send.
func acceptCmd() *cobra.Command {
	var confirm bool
	var req app.Request
	c := &cobra.Command{Use: "accept <chat>", Short: "Accept a message request, so Meta delivers the messages it held (a preview unless --confirm)", Args: cobra.ExactArgs(1)}
	c.RunE = func(cmd *cobra.Command, args []string) error {
		req.To, req.Op = args[0], "accept"
		return run(false, func(ctx context.Context, e *app.Env) error {
			if err := e.CheckWritable(); err != nil {
				return err
			}
			if err := e.CheckCooldown(); err != nil {
				return err
			}
			ch, err := e.ResolveSend(req.To, req.Pick)
			if err != nil {
				return err
			}
			if !ch.Request {
				return app.Exit(app.ExitUsage, "%s (%s) is not a message request (run `msgr sync --once`; `msgr chats list` marks requests)", chatLabel(ch), ch.ID)
			}
			desc := fmt.Sprintf("accept the message request %s (%s)", chatLabel(ch), ch.ID)
			if !confirm {
				if g.json {
					return emit(map[string]any{"accepted": false, "preview": desc, "hint": "add --confirm to accept"})
				}
				fmt.Fprintf(os.Stdout, "Preview: %s\nNothing was accepted. Add --confirm to accept it.\n", desc)
				return nil
			}
			if g.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, g.timeout)
				defer cancel()
			}
			req.To, req.Pick = ch.ID, 0 // the daemon must act on the chat just checked, not re-resolve a name
			res, viaDaemon, err := dispatch(ctx, e, req)
			if err != nil {
				return err
			}
			if g.json {
				return emit(map[string]any{"accepted": true, "chat": res.Chat, "via_daemon": viaDaemon})
			}
			fmt.Printf("Accepted (%s). chat=%s. Meta delivers the held messages now; `msgr sync --follow` stores them.\n", map[bool]string{true: "sync daemon", false: "own connection"}[viaDaemon], res.Chat)
			return nil
		})(cmd, args)
	}
	c.Flags().IntVar(&req.Pick, "pick", 0, "when the name is ambiguous, pick the Nth match (1-indexed)")
	c.Flags().BoolVar(&confirm, "confirm", false, "actually accept (without it only a preview is printed)")
	return c
}
