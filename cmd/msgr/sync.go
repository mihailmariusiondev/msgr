package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/mihailmariusiondev/msgr/internal/app"
	"github.com/mihailmariusiondev/msgr/internal/delegate"
	"github.com/mihailmariusiondev/msgr/internal/meta"
	"github.com/mihailmariusiondev/msgr/internal/store"
)

func syncCmd() *cobra.Command {
	var once, follow bool
	var idle, marketPoll time.Duration
	c := &cobra.Command{
		Use:   "sync",
		Short: "Mirror chats and messages into the local store (--follow keeps running and serves sends)",
		Long: "sync loads your inbox over LightSpeed, connects the encrypted-chat socket and stores what arrives.\n" +
			"--once stops after the account has been quiet for --idle-exit. --follow (the default) keeps both sockets open,\n" +
			"holds the store lock, and lets `msgr send` and `msgr media download` run through those sockets instead of opening new ones.",
		Args: cobra.NoArgs,
		RunE: run(false, func(ctx context.Context, e *app.Env) error {
			g.streaming = true
			if once && follow {
				return app.Exit(app.ExitUsage, "choose --once or --follow, not both")
			}
			if err := e.CheckWritable(); err != nil {
				return err
			}
			following := !once
			return e.WithSession(ctx, g.lockWait, func(s *meta.Session) error {
				s.Notify = func(m store.Message) { printLive(e, m) }
				if err := s.ConnectLS(ctx); err != nil {
					return err
				}
				if err := s.ConnectE2EE(ctx); err != nil {
					return err
				}
				if err := syncMarket(e, func() error { return s.SyncMarketplace(ctx) }); err != nil {
					return err
				}
				fmt.Fprintf(os.Stderr, "connected as %s (%d)\n", s.Saved.Name, s.Saved.UserID)
				stamp := func() { _ = e.DB.SetState(store.StateLastSync, strconv.FormatInt(time.Now().UnixMilli(), 10)) } // reads warn when this is old
				stamp()
				if !following {
					err := waitIdle(ctx, s, idle)
					stamp()
					return err
				}
				srvCtx, stop := context.WithCancel(ctx)
				defer stop()
				srvErr := make(chan error, 1)
				blocked := make(chan struct{}, 1)
				onBlock := func() {
					select {
					case blocked <- struct{}{}:
					default:
					}
				}
				go func() { srvErr <- delegate.Serve(srvCtx, e.Dir, e.Daemon(s, onBlock)) }()
				tick := time.NewTicker(time.Minute)
				defer tick.Stop()
				polled := time.Now()
				for {
					select {
					case <-ctx.Done():
						return nil
					case err := <-s.Err():
						return err
					case err := <-srvErr:
						return err
					case <-blocked:
						time.Sleep(time.Second) // shortcut: lets the answer of the call that tripped the cooldown reach its caller first
						return app.Exit(app.ExitBlocked, "cooldown started: closing both sockets, nothing more is sent")
					case <-tick.C:
						if e.CheckCooldown() != nil {
							return app.Exit(app.ExitBlocked, "cooldown is active: closing both sockets")
						}
						if err := s.Save(); err != nil {
							e.Log.Warn().Err(err).Msg("save state")
						}
						stamp()
						if marketPoll > 0 && time.Since(polled) >= marketPoll { // Meta does not push Marketplace messages to the socket
							polled = time.Now()
							pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
							err := syncMarket(e, func() error { return s.SyncMarketplace(pctx) })
							cancel()
							if err != nil {
								return err
							}
						}
					}
				}
			})
		}),
	}
	c.Flags().BoolVar(&once, "once", false, "sync until idle and exit")
	c.Flags().BoolVar(&follow, "follow", false, "keep syncing until Ctrl+C (default)")
	c.Flags().DurationVar(&marketPoll, "market-poll", 5*time.Minute, "how often --follow re-reads the Marketplace folders (0 = only at start)")
	c.Flags().DurationVar(&idle, "idle-exit", 30*time.Second, "exit after being idle (--once)")
	return c
}

// syncMarket reads the Marketplace folders, which the page does not list: a failure is only a warning, except a block,
// which is returned so the caller starts the cooldown and closes both sockets.
func syncMarket(e *app.Env, read func() error) error {
	err := read()
	if err == nil {
		return nil
	}
	if meta.Blocked(err) {
		return err
	}
	e.Log.Warn().Err(err).Msg("Marketplace folders not synced")
	return nil
}

func waitIdle(ctx context.Context, s *meta.Session, idle time.Duration) error {
	last := time.Now()
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-s.Err():
			return err
		case <-t.C:
			if a := s.LastActivity(); a.After(last) {
				last = a
			}
			if time.Since(last) >= idle {
				return nil
			}
		}
	}
}

func printLive(e *app.Env, m store.Message) {
	if g.json {
		_ = emitEvent(map[string]any{"event": "message", "chat": m.ChatID, "id": m.ID, "from_me": m.FromMe, "kind": m.Kind, "body": m.Body, "ts": m.TS})
		return
	}
	fmt.Printf("%s  %s  %s: %s\n", ts(m.TS), m.ChatID, who(e, m), clip(bodyOf(m), 120))
}

func who(e *app.Env, m store.Message) string {
	if m.FromMe {
		return "me"
	}
	if n := e.DB.ContactName(m.SenderID); n != "" {
		return n
	}
	return m.SenderID
}

func bodyOf(m store.Message) string {
	if m.Body != "" {
		return m.Body
	}
	return "[" + m.Kind + "]"
}
