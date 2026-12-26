package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mihailmariusiondev/msgr/internal/app"
	"github.com/mihailmariusiondev/msgr/internal/chrome"
	"github.com/mihailmariusiondev/msgr/internal/lock"
	"github.com/mihailmariusiondev/msgr/internal/meta"
)

func authCmd() *cobra.Command {
	c := &cobra.Command{Use: "auth", Short: "Log in to Messenger with pasted cookies, check or drop the session"}
	var cookies, cookieFile string
	var fromChrome bool
	login := &cobra.Command{
		Use:   "login",
		Short: "Save the c_user, xs and datr cookies of a logged-in facebook.com session and register this device",
		Long: "Copy the cookies once from your own logged-in browser (DevTools > Application > Cookies > facebook.com).\n" +
			"Accepted input: a Cookie header (c_user=..; xs=..; datr=..), a JSON export, or a pasted `Copy as cURL`.\n" +
			"Give it on stdin or with --cookie-file (a file only you can read). --cookies works too, but the value shows in `ps` and your shell history.\n" +
			"Nothing but the cookies is stored, with mode 0600.",
		Args: cobra.NoArgs,
		RunE: run(true, func(ctx context.Context, e *app.Env) error {
			if err := e.CheckWritable(); err != nil {
				return err
			}
			if err := e.CheckCooldown(); err != nil {
				return err
			}
			in := cookies
			if fromChrome {
				jar, err := chrome.Cookies(chrome.Profile(), "facebook.com")
				if err != nil {
					return app.Exit(app.ExitNotReady, "%v: open facebook.com once in Chrome, logged in", err)
				}
				b, _ := json.Marshal(jar)
				in = string(b)
			} else if cookieFile != "" {
				b, err := os.ReadFile(cookieFile)
				if err != nil {
					return err
				}
				if in = string(b); strings.TrimSpace(in) == "" { // never fall back to the terminal for a file that was asked for
					return app.Exit(app.ExitUsage, "%s is empty", cookieFile)
				}
			}
			if in == "" {
				if st, _ := os.Stdin.Stat(); st.Mode()&os.ModeCharDevice != 0 {
					fmt.Fprintln(os.Stderr, "Paste the cookies (Cookie header, JSON or curl), then press Ctrl+D:")
				}
				b, err := io.ReadAll(os.Stdin)
				if err != nil {
					return err
				}
				in = string(b)
			}
			jar, err := meta.ParseCookies(in)
			if err != nil {
				return app.Exit(app.ExitUsage, "%v", err)
			}
			l, err := lock.Acquire(ctx, e.Dir, g.lockWait)
			if err != nil {
				return app.LockError(err)
			}
			defer l.Release()
			s, err := meta.Login(ctx, e.Dir, e.DB, e.Log, jar)
			if err != nil {
				return e.Classify(err)
			}
			defer s.Close()
			if g.json {
				return emit(map[string]any{"user_id": s.Saved.UserID, "name": s.Saved.Name, "wa_device_id": s.Saved.DeviceID, "store": e.Dir})
			}
			fmt.Printf("Logged in as %s (%d), encrypted-chat device #%d\nStore: %s\n", s.Saved.Name, s.Saved.UserID, s.Saved.DeviceID, e.Dir)
			return nil
		}),
	}
	login.Flags().StringVar(&cookies, "cookies", "", "cookies as a Cookie header, JSON or curl command (visible in ps and shell history: prefer stdin or --cookie-file)")
	login.Flags().StringVar(&cookieFile, "cookie-file", "", "file holding the cookies")
	login.Flags().BoolVar(&fromChrome, "from-chrome", false, "read the cookies from the user's Chrome profile files on disk ($MSGR_CHROME_PROFILE; no browser is started); every command also does this by itself when the session is missing or dead")

	var check bool
	status := &cobra.Command{
		Use: "status", Short: "Show whether this store holds a session (--check asks Facebook)", Args: cobra.NoArgs,
		RunE: run(true, func(ctx context.Context, e *app.Env) error {
			sv, err := meta.LoadSaved(e.Dir)
			out := map[string]any{"store": e.Dir, "logged_in": err == nil}
			if err != nil {
				return &app.ExitError{Code: app.ExitNotReady, Err: err, Data: out} // the error line already says to run `msgr auth login`
			}
			names := make([]string, 0, len(sv.Cookies))
			for k := range sv.Cookies {
				names = append(names, k)
			}
			sort.Strings(names)
			out["user_id"], out["name"], out["cookies"], out["wa_device_id"], out["saved_at"] = sv.UserID, sv.Name, names, sv.DeviceID, sv.SavedAt.Format(time.RFC3339)
			out["cached_state"] = len(sv.State) > 0
			if check {
				if err := e.CheckCooldown(); err != nil {
					return err
				}
				out["valid"] = true
				e.Recheck = true
				if err := e.WithSession(ctx, g.lockWait, func(*meta.Session) error { return nil }); err != nil {
					out["valid"], out["error"] = false, err.Error()
					return withData(err, out)
				}
			}
			if g.json {
				return emit(out)
			}
			fmt.Printf("Logged in as %s (%d)\nCookies: %v\nEncrypted-chat device: #%d\nCached state: %v\nSaved: %s\nStore: %s\n", sv.Name, sv.UserID, names, sv.DeviceID, len(sv.State) > 0, sv.SavedAt.Format(time.RFC3339), e.Dir)
			if check {
				fmt.Println("Facebook accepts the session: yes")
			}
			return nil
		}),
	}
	status.Flags().BoolVar(&check, "check", false, "load the Messenger page to prove the cookies still work (uses the network)")

	var remote bool
	logout := &cobra.Command{
		Use: "logout", Short: "Delete the local session (--remote also removes this device's encrypted-chat registration at Meta)", Args: cobra.NoArgs,
		Long: "By default only session.json goes (device.db stays, so the next login reuses the same device). --remote also asks Meta to remove this program's encrypted-chat device,\n" +
			"which can end the Facebook web session the cookies came from, so use it only when you\n" +
			"no longer need that browser login either.",
		RunE: run(true, func(ctx context.Context, e *app.Env) error {
			if err := e.CheckWritable(); err != nil {
				return err
			}
			if remote { // an explicit remote request is refused, not silently downgraded, while Meta wants the user in the app
				if err := e.CheckCooldown(); err != nil {
					return err
				}
			}
			l, err := lock.Acquire(ctx, e.Dir, g.lockWait)
			if err != nil {
				return app.LockError(err)
			}
			defer l.Release()
			removed, err := meta.Logout(ctx, e.Dir, e.DB, e.Log, !remote)
			if err != nil {
				return e.Classify(err)
			}
			if g.json {
				return emit(map[string]any{"logged_out": true, "device_removed": removed})
			}
			switch {
			case removed:
				fmt.Println("Logged out and removed this device's encrypted-chat registration. The Facebook web session may have ended too.")
			case remote:
				fmt.Println("Logged out. There was no encrypted-chat device to remove at Meta.")
			default:
				fmt.Println("Logged out locally. Nothing was sent to Facebook, so the browser session is untouched. The encrypted-chat device is kept for the next login.")
			}
			return nil
		}),
	}
	logout.Flags().BoolVar(&remote, "remote", false, "also remove the encrypted-chat device at Meta (may end the web session)")
	c.AddCommand(login, status, logout)
	return c
}
