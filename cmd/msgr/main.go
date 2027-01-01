// msgr is a browserless Facebook Messenger CLI with the shape of wacli.
// Licence: AGPL-3.0-or-later (it links mautrix-meta's messagix, AGPL-3.0-or-later).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	streaming            bool // sync: NDJSON events precede the envelope
	ran                  bool // a command (not help or version) executed: --json then owes an envelope
	spacing              string
	spacingSet           bool
	wrote                bool     // a write left and was not refused: any later failure is exit 6
	settle               string   // the read that settles this command when its write is unconfirmed, if not the chat's messages
	warnings             []string // printed to stderr, or carried in the --json envelope
}

var g globals

func main() { os.Exit(execute(os.Args[1:])) }

// execute builds the command tree, runs it and returns the exit code.
// agentNotes is what an agent needs beyond the command list; it ends the root help.
const agentNotes = `

Reading:
- '--json doctor' first (offline; --live also connects). With --json every result is {schema_version, ok, outcome, exit_code, data, error}: read data.
- Exit 3: not logged in and the user's Chrome profile holds no newer session (commands copy it by themselves): open facebook.com once in that Chrome, or 'auth login --from-chrome'; never paste cookies.
- chats, messages and contacts read only the local store (what the last sync saw). When freshness matters: '--lock-wait 2m sync --once' (skip it with 'sync --follow' running). An old read warns; a missing chat or message usually just arrived: sync before saying it does not exist. sync writes the store, so --read-only goes on reads only.
- <name> is a chat id, a name or a fragment; an ambiguous one fails (--pick N). The chat is a flag: 'messages list --chat "<name>"'.
- Marketplace buyers are chats of kind marketplace, named "<buyer> · <listing title>"; sync fetches those folders. Reading never marks read; only 'send read --to CHAT --confirm' does (non-encrypted chats; the other side sees it: only when asked). A message request has request true; 'chats accept CHAT --confirm' accepts it.

Writing:
- Every write previews until --confirm: check recipient and full text; a write to a third party needs the requester's go-ahead on that exact text.
- --to takes a Facebook id (works before a chat exists), a chat id or the exact chat name; a fragment is refused. --reply-to is not wired for non-encrypted chats.
- Sends run one at a time, spaced: keep --send-spacing, never 0. Reads that hit Meta (contacts lookup, media download, group info) one at a time too: never fan out or loop them.
- send location: encrypted chats; send remove and chats mute: plain chats (encrypted: exit 7); chats disappear: encrypted one-to-one. chats delete (a group is left first; not Marketplace) and group leave cannot be undone: confirm the chat by id first. A message you did not write cannot be edited or unsent (exit 2). Group names are short (a longer one is refused).

Errors:
- Exit 6: it may have landed (a block, Ctrl+C or a local error after it left included): 'messages list --chat X --from-me --limit 5' before anything else, never resend blindly.
- Exit 5 with a cool-down: a checkpoint, 429 or rate limit blocked all network use for hours: stop, report, never loop. 'cooldown' shows it; 'cooldown --clear' only after the account was cleared in the official app. Trust the exit code, not the text; --json errors carry error.reason.
- Lists say truncated: raise --limit. In a pipe use 'set -o pipefail'; never '| head -c' the JSON.

Not here (still needs a browser; docs/COVERAGE.md): archive, mark unread, pin, report, nicknames, themes, polls, group pictures and descriptions, calls, Facebook groups, posts, Marketplace listings. Unofficial clients break Meta's terms: one slow action at a time, no bursts, no scripted retries.`

func execute(args []string) int {
	g = globals{}
	envelopeDone = false
	root := &cobra.Command{
		Use:     "msgr",
		Short:   "Facebook Messenger from the terminal, no browser",
		Long:    "msgr reads and sends Facebook Messenger chats (end-to-end encrypted ones included) over Meta's own protocols.\nmsgr is an unofficial client, not affiliated with Meta.\n\nExit codes: 0 ok, 1 failed, 2 usage, 3 not logged in, 4 no such chat, 5 blocked (cooldown, read-only, store busy),\n6 sent but not confirmed (check by hand, never retry blindly), 7 not built yet." + agentNotes,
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
	f.StringVar(&g.spacing, "send-spacing", "5s-15s", "gap between two sends: a duration or a min-max range; 0 disables pacing")
	root.PersistentPreRun = func(cmd *cobra.Command, _ []string) {
		g.spacingSet = cmd.Flags().Changed("send-spacing")
		// --help and --version never reach this; a completion script (completion bash, ...) and the shell's __complete print their own text
		g.ran = cmd.Name() != "help" && cmd.Name() != "completion" && !strings.HasPrefix(cmd.Name(), "__") && (!cmd.HasParent() || cmd.Parent().Name() != "completion")
	}
	root.AddCommand(authCmd(), syncCmd(), doctorCmd(), cooldownCmd(), chatsCmd(), messagesCmd(), sendCmd(), groupCmd(), contactsCmd(), mediaCmd(), historyCmd())

	for _, c := range root.Commands() { // a group (chats, messages, ...) must not print help text for `--json` or swallow a mistyped subcommand
		if len(c.Commands()) > 0 && c.Run == nil && c.RunE == nil {
			c.RunE = groupRun
		}
	}
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return app.Exit(app.ExitUsage, "%v", err) })
	g.json = wantsJSON(args) // after the flag defaults, before parsing: an unknown command fails before cobra reads any flag
	root.SetArgs(args)
	err := func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("unexpected failure: %v", p)
			}
		}()
		return root.Execute()
	}()
	if err == nil {
		if g.json && g.ran && !envelopeDone { // a command with nothing to report (sync, cooldown --clear)
			_ = writeEnvelope(success(nil))
		}
		return 0
	}
	code := exitCode(err)
	if g.wrote {
		code = app.ExitUnconfirmed
	}
	if g.json {
		if !envelopeDone {
			hint := ""
			if code == app.ExitUsage {
				hint = usageHint(root, args, err)
			}
			_ = writeEnvelope(failure(err, code, hint))
		}
	} else {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
	return code
}

// usagePrefixes are the messages cobra itself returns for a bad command line (flag parse errors are wrapped by SetFlagErrorFunc).
var usagePrefixes = []string{"unknown command ", "accepts ", "requires at least ", "requires at most ", "required flag(s) ", "invalid argument "}

// groupRun is the action of a command that only holds subcommands: help for a bare group, a usage error for a word that is none of them.
func groupRun(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("unknown command %q for %q", args[0], cmd.CommandPath())
	}
	if g.json {
		return app.Exit(app.ExitUsage, "%s needs a command", cmd.CommandPath())
	}
	return cmd.Help()
}

// withData attaches what the command could still report to its error (the failure envelope's data).
func withData(err error, data any) error {
	var ee *app.ExitError
	if errors.As(err, &ee) {
		c := *ee
		c.Data = data
		return &c
	}
	return &app.ExitError{Code: exitCode(err), Err: err, Data: data}
}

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
	if g.debug {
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
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM) // first: a signal always ends in the envelope
		defer stop()
		e, err := openEnv()
		if err != nil {
			return err
		}
		defer e.DB.Close()
		if timeout && g.timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, g.timeout)
			defer cancel()
		}
		return fn(ctx, e)
	}
}

// staleAfter is how old the last `sync` may be before a read says so; reads never touch the network.
const staleAfter = 5 * time.Minute

// reads is run for the commands that only read the local store: it warns when `sync` has not refreshed the store lately, because a
// message that reached Meta since then is simply not there yet (a chat "missing" from `chats list` is usually that).
func reads(fn func(ctx context.Context, e *app.Env) error) func(*cobra.Command, []string) error {
	return run(true, func(ctx context.Context, e *app.Env) error {
		if at := e.DB.StateTime(store.StateLastSync); !at.IsZero() && time.Since(at) > staleAfter {
			w := fmt.Sprintf("the store was last synced %s ago and reads are offline: run `msgr sync --once` first to see newer chats and messages", time.Since(at).Round(time.Minute))
			g.warnings = append(g.warnings, w)
			if !g.json {
				fmt.Fprintln(os.Stderr, "warning:", w)
			}
		}
		return fn(ctx, e)
	})
}

// emit prints a command's result as the success envelope (--json only).
func emit(v any) error { return writeEnvelope(success(v)) }

// emitEvent prints one line of the sync stream: NDJSON, not an envelope.
func emitEvent(v any) error { return json.NewEncoder(os.Stdout).Encode(v) }

func table(header []string, rows [][]string) {
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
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
