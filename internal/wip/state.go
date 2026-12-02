package wip

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"caravan/internal/syncengine"
)

// StateDir holds state.json and the run lock. Empty means
// ~/.config/caravan/wip-state, beside the sync engine's sync-state dir (not
// inside it: doctor and `daemon status` read every <name>.json there as a
// sync entry). Tests point it at a t.TempDir().
var StateDir = ""

func resolvedStateDir() string {
	if StateDir != "" {
		return StateDir
	}
	return filepath.Join(syncengine.StateDirPath(), "..", "wip-state")
}

// StatePath is the snapshot state file.
func StatePath() string { return filepath.Join(resolvedStateDir(), "state.json") }

// State remembers what was last pushed per repo, so an unchanged repo costs
// no network round trip, and when the last good run was (for doctor).
type State struct {
	LastSuccess int64                `json:"lastSuccess,omitempty"` // unixnano
	LastRun     int64                `json:"lastRun,omitempty"`
	Repos       map[string]RepoState `json:"repos"`
}

// RepoState is keyed by the repo's absolute path.
type RepoState struct {
	Fingerprint string `json:"fingerprint"`
	Snapshot    string `json:"snapshot"`
	Bare        string `json:"bare"`
	WipRef      string `json:"wipRef"`
	Time        int64  `json:"time"`
}

// LoadState reads the state file; a missing file is an empty state.
func LoadState() (*State, error) {
	st := &State{Repos: map[string]RepoState{}}
	data, err := os.ReadFile(StatePath())
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, st); err != nil {
		return nil, fmt.Errorf("%s: %w", StatePath(), err)
	}
	if st.Repos == nil {
		st.Repos = map[string]RepoState{}
	}
	return st, nil
}

func saveState(st *State) error {
	if err := os.MkdirAll(resolvedStateDir(), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return syncengine.WriteFileAtomic(StatePath(), append(data, '\n'), 0o600)
}

var errBusy = errors.New("another `caravan wip snapshot` is running")

// lock takes a non-blocking flock so a daemon run and a manual run never
// interleave their pushes and state writes.
func lock() (func(), error) {
	if err := os.MkdirAll(resolvedStateDir(), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(resolvedStateDir(), "snapshot.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errBusy
		}
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// Machine is this host's name in refs and the index: the short hostname,
// lowercased and made ref-safe. $CARAVAN_WIP_MACHINE overrides it.
func Machine() string {
	if m := os.Getenv("CARAVAN_WIP_MACHINE"); m != "" {
		return refSafe(strings.ToLower(m))
	}
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "unknown"
	}
	h, _, _ = strings.Cut(h, ".")
	return refSafe(strings.ToLower(h))
}

// refSafe maps anything outside [A-Za-z0-9._-] to '-' and trims what git
// refuses at the edges of a ref component.
func refSafe(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), ".-")
	for strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", ".")
	}
	out = strings.TrimSuffix(out, ".lock")
	if out == "" {
		return "x"
	}
	return out
}

// tildePath shows a path relative to the home dir as ~/…, which is also how
// it is matched across machines whose home dirs differ (/Users vs /home).
func tildePath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == home {
		return "~"
	}
	if rel, ok := strings.CutPrefix(p, home+string(filepath.Separator)); ok {
		return "~/" + filepath.ToSlash(rel)
	}
	return p
}
