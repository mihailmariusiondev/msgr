package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/spf13/cobra"

	"github.com/mihailmariusiondev/msgr/internal/app"
	"github.com/mihailmariusiondev/msgr/internal/delegate"
	"github.com/mihailmariusiondev/msgr/internal/lock"
	"github.com/mihailmariusiondev/msgr/internal/meta"
	"github.com/mihailmariusiondev/msgr/internal/pace"
)

type check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

func doctorCmd() *cobra.Command {
	var connect bool
	c := &cobra.Command{
		Use: "doctor", Short: "Diagnostics for store, session, encrypted-chat device, search and cooldown", Args: cobra.NoArgs,
		RunE: run(false, func(ctx context.Context, e *app.Env) error {
			var cs []check
			add := func(name string, ok bool, f string, a ...any) { cs = append(cs, check{name, ok, fmt.Sprintf(f, a...)}) }
			add("version", true, "%s (%s/%s, %s)", version, runtime.GOOS, runtime.GOARCH, runtime.Version())
			add("store", true, "%s", e.Dir)
			for _, f := range []string{"", "session.json", "device.db", "messages.db"} {
				p := filepath.Join(e.Dir, f)
				st, err := os.Stat(p)
				if err != nil {
					if f == "" || f == "messages.db" {
						add("file "+f, false, "%v", err)
					}
					continue
				}
				want := os.FileMode(0o600)
				if f == "" {
					want = 0o700
				}
				add("perms "+filepath.Base(p), st.Mode().Perm()&^want == 0, "%o", st.Mode().Perm())
			}
			var chats, msgs int
			_ = e.DB.QueryRow(`SELECT COUNT(*) FROM chats`).Scan(&chats)
			var probe int
			ferr := e.DB.QueryRow(`SELECT COUNT(*) FROM messages_fts`).Scan(&probe)
			_ = e.DB.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&msgs)
			add("search (FTS5)", ferr == nil, "%d chats, %d messages", chats, msgs)
			sv, err := meta.LoadSaved(e.Dir)
			if err != nil {
				add("session", false, "%v", err)
			} else {
				add("session", true, "%s (%d), saved %s", sv.Name, sv.UserID, sv.SavedAt.Format(time.RFC3339))
				add("encrypted-chat device", sv.DeviceID != 0, "device #%d", sv.DeviceID)
				age := "none"
				if len(sv.State) > 0 {
					age = time.Since(sv.SavedAt).Round(time.Minute).String() + " old (reusable for 24 h)"
				}
				add("cached state", true, "%s", age)
			}
			if until, why := pace.Active(e.DB); !until.IsZero() {
				add("cooldown", false, "until %s: %s", until.Format(time.RFC3339), why)
			} else {
				add("cooldown", true, "none")
			}
			daemon := delegate.Alive(e.Dir)
			add("sync daemon", true, "%s", map[bool]string{true: "running (holds the lock, sends are delegated)", false: "not running"}[daemon])
			if l, err := lock.Acquire(ctx, e.Dir, 0); err == nil {
				l.Release()
				add("store lock", true, "free")
			} else {
				add("store lock", daemon, "held by pid %s", lock.Owner(e.Dir))
			}
			if connect && daemon {
				add("connect", true, "skipped: the sync daemon holds the lock and both sockets are already up")
			}
			if connect && err == nil && !daemon {
				cerr := e.WithSession(ctx, g.lockWait, func(s *meta.Session) error {
					if err := s.ConnectLS(ctx); err != nil {
						return fmt.Errorf("LightSpeed: %w", err)
					}
					if err := s.ConnectE2EE(ctx); err != nil {
						return fmt.Errorf("encrypted chats: %w", err)
					}
					return nil
				})
				add("connect", cerr == nil, "LightSpeed + encrypted-chat sockets: %v", map[bool]string{true: "ok", false: fmt.Sprint(cerr)}[cerr == nil])
			}
			bad := 0
			for _, c := range cs {
				if !c.OK {
					bad++
				}
			}
			if g.json {
				if err := emit(map[string]any{"ok": bad == 0, "checks": cs}); err != nil {
					return err
				}
			} else {
				for _, c := range cs {
					mark := "ok  "
					if !c.OK {
						mark = "FAIL"
					}
					fmt.Printf("%s  %-22s %s\n", mark, c.Name, c.Detail)
				}
			}
			if bad > 0 {
				return app.Exit(app.ExitFailed, "%d check(s) failed", bad)
			}
			return nil
		}),
	}
	c.Flags().BoolVar(&connect, "connect", false, "also connect both sockets (uses the network, needs the store lock)")
	return c
}

func cooldownCmd() *cobra.Command {
	var clear bool
	c := &cobra.Command{
		Use: "cooldown", Short: "Show or clear the 12 h block that follows a checkpoint, challenge or rate limit", Args: cobra.NoArgs,
		RunE: run(true, func(ctx context.Context, e *app.Env) error {
			if clear {
				if err := e.CheckWritable(); err != nil {
					return err
				}
				if err := pace.Clear(e.DB); err != nil {
					return err
				}
			}
			until, why := pace.Active(e.DB)
			if g.json {
				out := map[string]any{"active": !until.IsZero(), "reason": why}
				if !until.IsZero() {
					out["until"] = until.Format(time.RFC3339)
				}
				return emit(out)
			}
			if until.IsZero() {
				fmt.Println("No cooldown.")
			} else {
				fmt.Printf("Cooldown until %s\nReason: %s\nResolve it in the official app or website, then run `msgr cooldown --clear`.\n", until.Format(time.RFC3339), why)
			}
			return nil
		}),
	}
	c.Flags().BoolVar(&clear, "clear", false, "clear the cooldown")
	return c
}

func historyCmd() *cobra.Command {
	c := &cobra.Command{Use: "history", Short: "Restore older encrypted history"}
	c.AddCommand(&cobra.Command{
		Use: "restore", Short: "Restore the PIN-protected encrypted chat backup (not available yet)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			err := errors.New("history restore is not available in this build: Messenger only delivers messages sent after this device registered, " +
				"and restoring the older ones needs the PIN-protected backup flow (mautrix-meta pkg/messagix/securehistory), which msgr has not wired yet")
			if g.json {
				_ = emit(map[string]any{"available": false, "reason": err.Error()})
			}
			return &app.ExitError{Code: app.ExitNotBuilt, Err: err}
		},
	})
	return c
}
