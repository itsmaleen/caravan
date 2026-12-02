package wip

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

const indexFile = "index.json"

// Index is the shared catalogue in the remote dir: one entry per (machine,
// local path). It is how an agent elsewhere answers "where is the work from
// ~/kahlo-wt-share on the MacBook?".
type Index struct {
	Version int          `json:"version"`
	Updated string       `json:"updated,omitempty"`
	Entries []IndexEntry `json:"entries"`
}

// IndexEntry describes the latest snapshot of one repo or worktree.
type IndexEntry struct {
	Machine        string `json:"machine"`
	Path           string `json:"path"` // ~-relative when under the home dir
	Bare           string `json:"bare"`
	Origin         string `json:"origin,omitempty"` // credentials stripped
	Branch         string `json:"branch"`
	Head           string `json:"head,omitempty"` // empty for an unborn branch
	Snapshot       string `json:"snapshot"`
	WipRef         string `json:"wip_ref"`
	LocalRefPrefix string `json:"local_ref_prefix"`
	Dirty          int    `json:"dirty"`             // files differing from HEAD
	Unpushed       *int   `json:"unpushed"`          // commits ahead of upstream; null = no upstream
	Dropped        int    `json:"dropped,omitempty"` // files left out (size or safety excludes)
	Time           string `json:"time"`              // RFC3339
}

func (e IndexEntry) when() time.Time {
	t, _ := time.Parse(time.RFC3339, e.Time)
	return t
}

func parseIndex(data []byte) (*Index, error) {
	idx := &Index{Version: 1}
	if len(data) == 0 {
		return idx, nil
	}
	if err := json.Unmarshal(data, idx); err != nil {
		return nil, fmt.Errorf("index.json: %w", err)
	}
	return idx, nil
}

// mergeIndex replaces entries with the same (machine, path) and keeps every
// other entry, in particular other machines'.
func mergeIndex(idx *Index, updates []IndexEntry, now time.Time) *Index {
	key := func(e IndexEntry) string { return e.Machine + "\x00" + e.Path }
	byKey := map[string]IndexEntry{}
	for _, e := range idx.Entries {
		byKey[key(e)] = e
	}
	for _, e := range updates {
		byKey[key(e)] = e
	}
	out := &Index{Version: 1, Updated: now.UTC().Format(time.RFC3339)}
	for _, e := range byKey {
		out.Entries = append(out.Entries, e)
	}
	sort.Slice(out.Entries, func(i, j int) bool {
		a, b := out.Entries[i], out.Entries[j]
		if a.Machine != b.Machine {
			return a.Machine < b.Machine
		}
		return a.Path < b.Path
	})
	return out
}

func jsonIndent(v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
