package pace

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// countKeep is how long a counted request stays in the file, as in cli-session.
const countKeep = 8 * 24 * time.Hour

// CountFile is the count of the Facebook account whose store is `dir`, in the place where every program that asks a site adds its
// requests (cli-session's counts).
func CountFile(dir string) string {
	name := "facebook"
	if filepath.Base(filepath.Dir(dir)) == "accounts" {
		name += "." + filepath.Base(dir)
	}
	home, _ := os.UserHomeDir() // without HOME the path is relative and Count fails or writes under the working directory
	return filepath.Join(home, ".local", "state", "cli-session", "counts", name+".json")
}

// Count adds one request to the shared count at `path`: a JSON list of [unix time, weight], changed under a flock on its .lock file.
// It counts only: msgr holds no cap.
func Count(path string) error {
	if err := count(path); err != nil {
		return fmt.Errorf("nothing was sent: the shared request count cannot be used: %w", err)
	}
	return nil
}

func count(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(strings.TrimSuffix(path, ".json")+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close() // closing releases the flock
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	var rows [][2]float64
	raw, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(raw, &rows)
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return err
	}
	now := float64(time.Now().UnixMicro()) / 1e6
	kept := [][2]float64{}
	for _, row := range rows {
		if row[0] > now-countKeep.Seconds() {
			kept = append(kept, row)
		}
	}
	if raw, err = json.Marshal(append(kept, [2]float64{now, 1})); err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
