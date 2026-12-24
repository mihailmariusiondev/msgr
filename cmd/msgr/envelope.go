package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/mihailmariusiondev/msgr/internal/app"
)

// With --json every outcome is one envelope on stdout, usage errors included (the family contract of the own CLIs):
// {schema_version, ok, outcome, exit_code, data, error{code, message, retryable, write_happened, next_step}}.
const schemaVersion = 2

type envError struct {
	Code          string `json:"code"` // closed set: usage, auth, blocked, cooling_down, not_found, upstream, drift, conflict, local
	Message       string `json:"message"`
	Retryable     bool   `json:"retryable"`
	WriteHappened any    `json:"write_happened"` // false, or "unknown" (exit 6)
	NextStep      string `json:"next_step"`
	Reason        string `json:"reason,omitempty"` // exit 5 alone cannot tell a Meta block from a busy store
}

type envelope struct {
	SchemaVersion int       `json:"schema_version"`
	OK            bool      `json:"ok"`
	Outcome       string    `json:"outcome"`
	ExitCode      int       `json:"exit_code"`
	Data          any       `json:"data"`
	Error         *envError `json:"error"`
	Warnings      []string  `json:"warnings,omitempty"` // advice that does not change the outcome (a stale store)
	*page                   // truncated and next_cursor, beside the data because it is a list
}

type page struct {
	Truncated  any `json:"truncated"`   // true: more rows exist than --limit let through; null: Meta does not say (contacts lookup)
	NextCursor any `json:"next_cursor"` // always null: the lists cannot be resumed, raise --limit
}

// exitTable is the family table (ours: 4 = not found by key, 6 = sent but unconfirmed, 7 = not built).
var exitTable = map[string]string{
	"0": "ok, preview or empty", "1": "local failure", "2": "usage", "3": "not logged in", "4": "no such chat",
	"5": "blocked (cooldown, read-only, store busy)", "6": "sent, outcome unconfirmed (check by hand, never retry blindly)", "7": "not built yet",
}

var envelopeDone bool // an envelope already went out: main must not print a second one

func writeEnvelope(e envelope) error {
	envelopeDone = true
	e.Warnings = g.warnings
	enc := json.NewEncoder(os.Stdout)
	if !g.streaming { // sync prints event lines first: its closing envelope is one line too, so the last line of stdout is the envelope
		enc.SetIndent("", "  ")
	}
	return enc.Encode(e)
}

// emitList prints the rows of a list command and whether --limit cut them (nil: unknown).
func emitList(rows, cut any) error {
	e := success(rows)
	e.page = &page{Truncated: cut}
	return writeEnvelope(e)
}

// oneMore is the row count to ask the store for so that limited can tell a full list from a cut one.
func oneMore(limit int) int {
	if limit > 0 {
		return limit + 1
	}
	return limit
}

func limited[T any](rows []T, limit int) ([]T, bool) {
	if limit > 0 && len(rows) > limit {
		return rows[:limit], true
	}
	return rows, false
}

// noteCut ends a cut table with a line that says so.
func noteCut(cut bool) {
	if cut {
		fmt.Println("TRUNCATED: more rows exist, raise --limit")
	}
}

// success wraps a command's payload; a preview (nothing was changed) says so in the outcome.
func success(v any) envelope {
	outcome := "ok"
	if m, ok := v.(map[string]any); ok {
		if _, preview := m["preview"]; preview {
			outcome = "preview"
		}
	}
	return envelope{SchemaVersion: schemaVersion, OK: true, Outcome: outcome, Data: v}
}

// failure maps an error to its envelope: a closed code, whether a retry is sane and the next command.
func failure(err error, code int, hint string) envelope {
	var ee *app.ExitError
	reason, data := "", any(nil)
	if errors.As(err, &ee) {
		reason, data = ee.Reason, ee.Data
	}
	out := &envError{Message: err.Error(), WriteHappened: false, Reason: reason}
	outcome := ""
	switch code {
	case app.ExitUsage:
		out.Code, out.NextStep = "usage", hint
	case app.ExitNotReady:
		out.Code, out.NextStep = "auth", "Run `msgr auth login --from-chrome` (Chrome profile files) or paste cookies with `msgr auth login`, then retry."
	case app.ExitNoChat:
		out.Code, out.NextStep = "not_found", "Run `msgr sync --once`, then `msgr chats list`; pick the chat by id or exact name."
	case app.ExitBlocked:
		switch reason {
		case "cooldown":
			out.Code, out.NextStep = "cooling_down", "Resolve the checkpoint in the official app or website (the account holder does this), then `msgr cooldown --clear`. Do not retry."
		case "busy":
			out.Code, out.Retryable, out.NextStep = "blocked", true, "Another msgr process holds the store: retry with `--lock-wait 120s`."
		case "read-only":
			out.Code, out.NextStep = "blocked", "Run it without --read-only (or unset MSGR_READONLY)."
		default:
			out.Code, out.NextStep = "blocked", "Meta blocked the request and a 12 h cooldown started: the account holder checks the account in the official app, then `msgr cooldown --clear`."
		}
	case app.ExitUnconfirmed:
		out.Code, outcome, out.WriteHappened = "upstream", "unconfirmed", "unknown"
		settle := "`msgr sync --once` then `msgr messages list --chat ID --limit 5`"
		if g.settle != "" {
			settle = g.settle
		}
		out.NextStep = "It may have landed: run " + settle + " (after the cooldown, if `msgr cooldown` shows one); never resend blindly."
	case app.ExitNotBuilt:
		out.Code, outcome, out.NextStep = "local", "not_built", "This feature is not available in this build."
	default:
		out.Code, out.NextStep = "local", "Run `msgr doctor` to see the store, session and cooldown state."
	}
	if outcome == "" {
		outcome = out.Code
	}
	return envelope{SchemaVersion: schemaVersion, Outcome: outcome, ExitCode: code, Data: data, Error: out}
}

// wantsJSON reports --json (or --json=true) before cobra parses anything, so an unknown command or flag still answers as an envelope.
func wantsJSON(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--json" || (strings.HasPrefix(a, "--json=") && a != "--json=false" && a != "--json=0") {
			return true
		}
	}
	return false
}

// usageHint is the usage error's next_step: the full corrected command when one valid word is one slip away from the bad one
// (a typo in a command or a flag, a chat given as a positional), else the --help to run.
func usageHint(root *cobra.Command, args []string, err error) string {
	cmd, _, _ := root.Find(args)
	if cmd == nil {
		cmd = root
	}
	help := fmt.Sprintf("Run `%s --help`.", cmd.CommandPath())
	msg := err.Error()
	swap := func(bad, good string) string {
		fixed := make([]string, len(args))
		for i, a := range args {
			fixed[i] = a
			if a == bad || strings.HasPrefix(a, bad+"=") {
				fixed[i] = good + strings.TrimPrefix(a, bad)
			}
		}
		return "Did you mean `msgr " + strings.Join(fixed, " ") + "`?"
	}
	closest := func(bad string, pool []string) string {
		var near []string
		for _, c := range pool {
			if len(strings.TrimLeft(bad, "-")) > 2 && oneSlip(bad, c) {
				near = append(near, c)
			}
		}
		if len(near) != 1 { // none, or two that can mean opposite things: no guess
			return ""
		}
		return near[0]
	}
	if m := regexp.MustCompile(`unknown flag: (--[\w-]+)`).FindStringSubmatch(msg); m != nil {
		var pool []string
		cmd.Flags().VisitAll(func(f *pflag.Flag) {
			if !f.Hidden {
				pool = append(pool, "--"+f.Name)
			}
		})
		if c := closest(m[1], pool); c != "" {
			return swap(m[1], c)
		}
	} else if m := regexp.MustCompile(`unknown command "([^"]+)"`).FindStringSubmatch(msg); m != nil {
		var pool []string
		for _, c := range cmd.Commands() {
			if !c.Hidden {
				pool = append(pool, c.Name())
			}
		}
		if c := closest(m[1], pool); c != "" {
			return swap(m[1], c)
		}
		if f := cmd.Flags().Lookup("chat"); f != nil { // `messages list <id>`: the chat is a flag
			return fmt.Sprintf("The chat is a flag, not a positional: `msgr %s --chat %s`.", strings.TrimPrefix(cmd.CommandPath(), "msgr "), m[1])
		}
	}
	return help
}

// oneSlip: is b one letter added, missing or changed, or two neighbours swapped, away from a? Looser matching also passes opposites (--unread, --read).
func oneSlip(a, b string) bool {
	for a != "" && b != "" && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	for a != "" && b != "" && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	return max(len(a), len(b)) <= 1 || (len(a) == 2 && len(b) == 2 && a[0] == b[1] && a[1] == b[0])
}
