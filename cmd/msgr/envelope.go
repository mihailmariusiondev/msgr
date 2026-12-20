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
		out.NextStep = "It may have been delivered: run `msgr sync --once` then `msgr messages list --chat ID --limit 5`; never resend blindly."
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

// usageHint is the usage error's next_step: the full corrected command when a valid word is close to the bad one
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
		best, dist := "", 3
		for _, c := range pool {
			if d := levenshtein(bad, c); d < dist && d*2 <= len(bad) {
				best, dist = c, d
			}
		}
		return best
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

func levenshtein(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}
