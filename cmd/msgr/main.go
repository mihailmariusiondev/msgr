// msgr is a browserless Facebook Messenger CLI with the shape of wacli.
// Licence: AGPL-3.0-or-later (it links mautrix-meta's messagix, AGPL-3.0-or-later).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"

	"github.com/mihailmariusiondev/msgr/internal/app"
	"github.com/mihailmariusiondev/msgr/internal/config"
	"github.com/mihailmariusiondev/msgr/internal/pace"
	"github.com/mihailmariusiondev/msgr/internal/store"
)

var version = "dev"

type globals struct {
	store, account       string
	json, readOnly, full bool
	lockWait, timeout    time.Duration
	debug                bool
	spacing              string
	spacingSet           bool
}

var g globals

func main() { os.Exit(execute(os.Args[1:])) }

// execute builds the command tree, runs it and returns the exit code.
func execute(args []string) int {
	g = globals{}
	root := &cobra.Command{
		Use:     "msgr",
		Short:   "Facebook Messenger from the terminal, no browser",
		Long:    "msgr reads and sends Facebook Messenger chats (end-to-end encrypted ones included) over Meta's own protocols.\nUse a throwaway account first: unofficial clients break Meta's terms and trigger checkpoints.\n\nExit codes: 0 ok, 1 failed, 2 usage, 3 not logged in, 4 no such chat, 5 blocked (cooldown, read-only, store busy),\n6 sent but not confirmed (check by hand, never retry blindly), 7 not built yet.",
		Version: version, SilenceUsage: true, SilenceErrors: true,
	}
	f := root.PersistentFlags()
	f.StringVar(&g.account, "account", "", "named account (store <base>/accounts/NAME)")
	f.StringVar(&g.store, "store", "", "store directory (default: $MSGR_STORE_DIR, then ~/.local/share/msgr)")
	f.BoolVar(&g.json, "json", false, "output JSON instead of human-readable text")
	f.BoolVar(&g.readOnly, "read-only", os.Getenv("MSGR_READONLY") == "1", "reject commands that write Messenger or the local store (or set MSGR_READONLY=1)")
	f.BoolVar(&g.full, "full", false, "disable truncation in table output")
	f.DurationVar(&g.lockWait, "lock-wait", 0, "wait for the store lock before failing (write commands)")
	f.DurationVar(&g.timeout, "timeout", 5*time.Minute, "command timeout (non-sync commands)")
	f.BoolVar(&g.debug, "debug", false, "log transport details to stderr")
	f.StringVar(&g.spacing, "send-spacing", "5s-15s", "gap between two sends: a duration or a min-max range; 0 disables pacing and raises the ban risk")
	root.PersistentPreRun = func(cmd *cobra.Command, _ []string) { g.spacingSet = cmd.Flags().Changed("send-spacing") }
	root.AddCommand(authCmd(), syncCmd(), doctorCmd(), cooldownCmd(), chatsCmd(), messagesCmd(), sendCmd(), groupCmd(), contactsCmd(), mediaCmd(), historyCmd())

	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return app.Exit(app.ExitUsage, "%v", err) })
	root.SetArgs(args)
	err := root.Execute()
	if err == nil {
		return 0
	}
	code := exitCode(err)
	if g.json {
		out := map[string]any{"error": err.Error(), "code": code}
		var ee *app.ExitError
		if errors.As(err, &ee) && ee.Reason != "" {
			out["reason"] = ee.Reason
		}
		_ = json.NewEncoder(os.Stderr).Encode(out)
	} else {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
	return code
}

// usagePrefixes are the messages cobra itself returns for a bad command line (flag parse errors are wrapped by SetFlagErrorFunc).
var usagePrefixes = []string{"unknown command ", "accepts ", "requires at least ", "requires at most ", "required flag(s) ", "invalid argument "}

// exitCode maps an error to the process exit code. Only cobra's own wording counts as usage, never a runtime error
// that happens to contain "required" or "flag".
func exitCode(err error) int {
	var ee *app.ExitError
	if errors.As(err, &ee) {
		return ee.Code
	}
	for _, p := range usagePrefixes {
		if strings.HasPrefix(err.Error(), p) {
			return app.ExitUsage
		}
	}
	return app.ExitFailed
}

func logger() zerolog.Logger {
	lvl := zerolog.ErrorLevel // messagix and whatsmeow log routine retries at warn level
	if g.debug || os.Getenv("MSGR_LOG") == "debug" {
		lvl = zerolog.DebugLevel
	}
	zerolog.SetGlobalLevel(lvl)
	return zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: "15:04:05"}).Level(lvl).With().Timestamp().Logger()
}

// openEnv resolves the store and opens messages.db.
func openEnv() (*app.Env, error) {
	dir, err := config.StoreDir(g.store, g.account, g.readOnly)
	if err != nil {
		return nil, app.Exit(app.ExitUsage, "%v", err)
	}
	sp, err := pace.ParseRange(g.spacing)
	if err != nil {
		return nil, app.Exit(app.ExitUsage, "%v", err)
	}
	return app.Open(dir, logger(), g.readOnly, sp)
}

// run is the wrapper every command uses: it opens the store and gives fn a context that ends on Ctrl+C or the timeout.
func run(timeout bool, fn func(ctx context.Context, e *app.Env) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		e, err := openEnv()
		if err != nil {
			return err
		}
		defer e.DB.Close()
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if timeout && g.timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, g.timeout)
			defer cancel()
		}
		return fn(ctx, e)
	}
}

func emit(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func table(w io.Writer, header []string, rows [][]string) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(header, "\t"))
	for _, r := range rows {
		fmt.Fprintln(tw, strings.Join(r, "\t"))
	}
	tw.Flush()
}

func clip(s string, n int) string {
	s = strings.NewReplacer("\n", " ", "\t", " ").Replace(s)
	if g.full || len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

func ts(ms int64) string {
	if ms == 0 {
		return "-"
	}
	return time.UnixMilli(ms).Local().Format("2006-01-02 15:04:05")
}

func chatLabel(c store.Chat) string {
	if c.Name != "" {
		return c.Name
	}
	return c.ID
}
