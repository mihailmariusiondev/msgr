package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/mihailmariusiondev/msgr/internal/app"
	"github.com/mihailmariusiondev/msgr/internal/config"
	"github.com/mihailmariusiondev/msgr/internal/delegate"
	"github.com/mihailmariusiondev/msgr/internal/lock"
	"github.com/mihailmariusiondev/msgr/internal/meta"
	"github.com/mihailmariusiondev/msgr/internal/pace"
	"github.com/mihailmariusiondev/msgr/internal/store"
)

type check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// openDoctorEnv opens the store for a diagnosis that must not change it: no legacy-store move, and a store that has no
// messages.db yet stays missing (the report says so) instead of being created. With connect the normal open applies.
func openDoctorEnv(connect bool) (*app.Env, error) {
	if connect {
		return openEnv()
	}
	dir, err := config.StoreDir(g.store, g.account, true)
	if err != nil {
		return nil, app.Exit(app.ExitUsage, "%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "messages.db")); err != nil {
		return &app.Env{Dir: dir, ReadOnly: true}, nil
	}
	return openEnv()
}

func doctorCmd() *cobra.Command {
	var connect bool
	c := &cobra.Command{
		Use: "doctor", Short: "Diagnostics for store, session, encrypted-chat device, search and cooldown (offline; writes nothing)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := openDoctorEnv(connect)
			if err != nil {
				return err
			}
			if e.DB != nil {
				defer e.DB.Close()
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			var cs []check
			connectCode := app.ExitFailed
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
			if e.DB != nil {
				var chats, msgs int
				_ = e.DB.QueryRow(`SELECT COUNT(*) FROM chats`).Scan(&chats)
				var probe int
				ferr := e.DB.QueryRow(`SELECT COUNT(*) FROM messages_fts`).Scan(&probe)
				_ = e.DB.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&msgs)
				add("search (FTS5)", ferr == nil, "%d chats, %d messages", chats, msgs)
				if at := e.DB.StateTime(store.StateLastSync); !at.IsZero() {
					add("last sync", true, "%s ago (reads are offline; `msgr sync --once` refreshes)", time.Since(at).Round(time.Second))
				}
			}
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
			if until, why := activeCooldown(e); !until.IsZero() {
				if end := pace.Date(until); end != "" {
					why = "until " + end + ": " + why
				}
				add("cooldown", false, "%s", why)
			} else {
				add("cooldown", true, "none")
			}
			daemon := delegate.Alive(e.Dir)
			add("sync daemon", true, "%s", map[bool]string{true: "running (holds the lock, sends are delegated)", false: "not running"}[daemon])
			if free, err := lock.Probe(e.Dir); err == nil && free {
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
				if cerr != nil {
					connectCode = exitCode(cerr)
				}
				add("connect", cerr == nil, "LightSpeed + encrypted-chat sockets: %v", map[bool]string{true: "ok", false: fmt.Sprint(cerr)}[cerr == nil])
			}
			bad, next, code := 0, "msgr chats list", 0
			for _, c := range cs {
				if !c.OK {
					bad++
					if bad == 1 { // the first failing check says why: 3 no session, 5 cooldown, else 1
						next, code = nextFor(c.Name)
						if c.Name == "connect" {
							code = connectCode
						}
					}
				}
			}
			data := map[string]any{"checks": cs, "exit_codes": exitTable, "next_command": next}
			if g.json && bad == 0 {
				return emit(data)
			}
			if !g.json {
				for _, c := range cs {
					mark := "ok  "
					if !c.OK {
						mark = "FAIL"
					}
					fmt.Printf("%s  %-22s %s\n", mark, c.Name, c.Detail)
				}
			}
			if bad > 0 {
				return &app.ExitError{Code: code, Err: fmt.Errorf("%d check(s) failed", bad), Data: data}
			}
			return nil
		},
	}
	c.Flags().BoolVar(&connect, "live", false, "also connect both sockets (uses the network, needs the store lock)")
	c.Flags().BoolVar(&connect, "connect", false, "same as --live")
	_ = c.Flags().MarkHidden("connect")
	return c
}

// nextFor is the command that mends a failing check and the exit code doctor ends with (the contract's doctor exits: 0, 3, 5; else 1).
func nextFor(name string) (string, int) {
	switch name {
	case "cooldown":
		return "msgr cooldown", app.ExitBlocked
	case "session", "connect":
		return "msgr auth login --from-chrome", app.ExitNotReady
	case "file ", "file messages.db":
		return "msgr auth login --from-chrome", app.ExitNotReady // no store yet: not logged in
	}
	return "msgr doctor", app.ExitFailed
}

// activeCooldown reads the cooldown without a store (none) so a missing messages.db is not an error.
func activeCooldown(e *app.Env) (time.Time, string) {
	if e.DB == nil {
		return time.Time{}, ""
	}
	return pace.Active(e.DB)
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
				if end := pace.Date(until); !until.IsZero() && end != "" {
					out["until"] = end
				}
				return emit(out)
			}
			if until.IsZero() {
				fmt.Println("No cooldown.")
			} else {
				end := pace.Date(until)
				if end != "" {
					end = " until " + end
				}
				fmt.Printf("Cooldown%s\nReason: %s\nResolve it in the official app or website, then run `msgr cooldown --clear`.\n", end, why)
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
			return &app.ExitError{Code: app.ExitNotBuilt, Err: err, Data: map[string]any{"available": false, "reason": err.Error()}}
		},
	})
	return c
}
