package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow/store/sqlstore"

	"github.com/mihailmariusiondev/msgr/internal/store"
)

// ParseCookies accepts the three things people paste: a Cookie header ("c_user=1; xs=2; datr=3"), a JSON export
// (an object name->value, or a list of {"name","value"} objects as browser extensions write it), or a `curl` command.
func ParseCookies(in string) (map[string]string, error) {
	in = strings.TrimSpace(in)
	out := map[string]string{}
	switch {
	case strings.HasPrefix(in, "{"):
		var obj map[string]any
		if err := json.Unmarshal([]byte(in), &obj); err != nil {
			return nil, fmt.Errorf("cookie JSON: %w", err)
		}
		for k, v := range obj {
			if s, ok := v.(string); ok {
				out[k] = s
			}
		}
	case strings.HasPrefix(in, "["):
		var list []struct{ Name, Value string }
		if err := json.Unmarshal([]byte(in), &list); err != nil {
			return nil, fmt.Errorf("cookie JSON: %w", err)
		}
		for _, c := range list {
			out[c.Name] = c.Value
		}
	default:
		header := in
		if strings.Contains(in, "curl") {
			m := curlCookie.FindStringSubmatch(in)
			if m == nil {
				return nil, errors.New("no cookie header or -b option found in the curl command")
			}
			header = m[1] + m[2] + m[3] + m[4]
		}
		header = regexp.MustCompile(`(?i)^cookie:\s*`).ReplaceAllString(strings.TrimSpace(header), "")
		for _, part := range strings.Split(header, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
			if !ok || k == "" {
				continue
			}
			if u, err := url.PathUnescape(v); err == nil && strings.ContainsAny(v, "%") {
				v = u
			}
			out[k] = v
		}
	}
	for _, need := range []string{"c_user", "xs", "datr"} {
		if out[need] == "" {
			return nil, fmt.Errorf("cookie %q missing: copy c_user, xs and datr from a logged-in facebook.com session", need)
		}
	}
	return KeepCookies(out), nil
}

// KeepCookies is the part of a Facebook cookie jar a session needs.
func KeepCookies(jar map[string]string) map[string]string {
	keep := map[string]string{}
	for _, k := range []string{"c_user", "xs", "datr", "sb", "wd", "fr"} {
		if v := jar[k]; v != "" {
			keep[k] = v
		}
	}
	return keep
}

// curlCookie finds -H 'cookie: ...' / --header "Cookie: ..." / -b '...' / --cookie '...' in a pasted curl command.
var curlCookie = regexp.MustCompile(`(?is)(?:-H|--header)\s+(?:'[Cc]ookie:\s*([^']*)'|"[Cc]ookie:\s*([^"]*)")|(?:-b|--cookie)\s+(?:'([^']*)'|"([^"]*)")`)

// Login validates pasted cookies by loading the Messenger page, registers the encrypted-chat device and writes session.json.
func Login(ctx context.Context, dir string, db *store.DB, log zerolog.Logger, jar map[string]string) (*Session, error) {
	id := jar["c_user"]
	var uid int64
	if _, err := fmt.Sscan(id, &uid); err != nil || uid == 0 {
		return nil, fmt.Errorf("c_user %q is not a Facebook id", id)
	}
	saved := &Saved{Cookies: jar, UserID: uid}
	if old, err := LoadSaved(dir); err == nil && old.UserID == uid {
		saved.DeviceID = old.DeviceID // same account: keep its encrypted-chat device
	}
	s, err := newSession(ctx, dir, db, log, saved)
	if err != nil {
		return nil, err
	}
	if saved.DeviceID == 0 { // a local logout keeps device.db: reuse its device instead of registering another one
		if saved.DeviceID, err = storedDevice(ctx, s.cont, id); err != nil {
			s.Discard()
			return nil, err
		}
	}
	// A failed login must leave no half-valid session.json behind, so errors drop the session without saving.
	if err = s.Prepare(ctx, false); err != nil {
		s.Discard()
		return nil, err
	}
	if err = s.ConnectE2EE(ctx); err != nil {
		s.Discard()
		return nil, err
	}
	if err = s.Save(); err != nil {
		s.Discard()
		return nil, err
	}
	return s, nil
}

// storedDevice is the encrypted-chat device number device.db holds for this account (0 when none).
func storedDevice(ctx context.Context, cont *sqlstore.Container, uid string) (uint16, error) {
	devs, err := cont.GetAllDevices(ctx)
	if err != nil {
		return 0, fmt.Errorf("read device.db: %w", err)
	}
	for _, d := range devs {
		if d.ID != nil && d.ID.User == uid {
			return d.ID.Device, nil
		}
	}
	return 0, nil
}

// Logout drops the session. Locally (the default) only session.json goes: device.db stays, so the next login reuses
// the same encrypted-chat device instead of registering another one at Meta. With local false it first removes that
// device from the account and deletes device.db too; removed says whether Meta confirmed it. On a remote failure
// everything stays, so the logout can be retried. (The removal can also end the browser's Facebook session.)
func Logout(ctx context.Context, dir string, db *store.DB, log zerolog.Logger, local bool) (removed bool, err error) {
	s, err := Open(ctx, dir, db, log)
	if err != nil {
		return false, err
	}
	defer s.Discard()
	files := []string{"session.json"}
	if !local {
		files = append(files, "device.db", "device.db-wal", "device.db-shm")
		if s.Saved.DeviceID != 0 {
			if err = s.Prepare(ctx, false); err == nil {
				if err = s.ConnectE2EE(ctx); err == nil {
					err = s.wa.Logout(ctx)
				}
			}
			if err != nil {
				return false, fmt.Errorf("could not remove the encrypted-chat device at Meta, nothing deleted locally: %w", err)
			}
			removed = true
		}
	}
	s.Discard()
	for _, f := range files {
		if err = os.Remove(filepath.Join(dir, f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
	}
	return removed, nil
}
