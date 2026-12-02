package wip

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"caravan/internal/manifest"
)

// readRemoteIndex loads index.json from the remote.
func readRemoteIndex(spec string) (*remote, *Index, error) {
	r, err := parseRemote(spec)
	if err != nil {
		return nil, nil, err
	}
	data, err := r.readIndex()
	if err != nil {
		return nil, nil, err
	}
	idx, err := parseIndex(data)
	if err != nil {
		return nil, nil, err
	}
	return r, idx, nil
}

// List prints the remote index as a table, or as JSON.
func List(spec string, asJSON bool, w io.Writer, now time.Time) error {
	_, idx, err := readRemoteIndex(spec)
	if err != nil {
		return err
	}
	if asJSON {
		b, err := jsonIndent(idx)
		if err != nil {
			return err
		}
		_, err = w.Write(b)
		return err
	}
	if len(idx.Entries) == 0 {
		fmt.Fprintln(w, "wip: index is empty (no snapshot pushed yet)")
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MACHINE\tPATH\tBRANCH\tDIRTY\tUNPUSHED\tAGE\tBARE")
	for _, e := range idx.Entries {
		unp := "-"
		if e.Unpushed != nil {
			unp = fmt.Sprint(*e.Unpushed)
		}
		age := "?"
		if t := e.when(); !t.IsZero() {
			age = now.Sub(t).Round(time.Second).String()
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%s\n", e.Machine, e.Path, e.Branch, e.Dirty, unp, age, e.Bare)
	}
	return tw.Flush()
}

// FetchOptions configures `caravan wip fetch`.
type FetchOptions struct {
	Remote  string
	Target  string // bare name (with or without .git) or a local path
	Machine string // optional filter
	Dest    string // optional; default ~/caravan-wip-checkouts/<name>-<branch>
	Force   bool   // discard local changes/commits in an existing DEST
	Log     io.Writer
}

// matchEntries finds the index entries a fetch target names: a bare repo
// name, else a path (compared in ~/ form, so a MacBook path typed on Linux
// still matches), else a path's last element.
func matchEntries(idx *Index, target, machine string) []IndexEntry {
	filter := func(pred func(IndexEntry) bool) []IndexEntry {
		var out []IndexEntry
		for _, e := range idx.Entries {
			if machine != "" && e.Machine != machine {
				continue
			}
			if pred(e) {
				out = append(out, e)
			}
		}
		return out
	}
	bare := strings.TrimSuffix(target, ".git") + ".git"
	if m := filter(func(e IndexEntry) bool { return e.Bare == bare }); len(m) > 0 {
		return m
	}
	t := strings.TrimSuffix(target, "/")
	tp := t
	if filepath.IsAbs(t) {
		tp = tildePath(filepath.Clean(t))
	}
	if m := filter(func(e IndexEntry) bool { return e.Path == tp || e.Path == t }); len(m) > 0 {
		return m
	}
	base := filepath.Base(t)
	return filter(func(e IndexEntry) bool { return filepath.Base(e.Path) == base })
}

// Fetch checks the newest matching snapshot out into a local working copy and
// returns its path.
func Fetch(o FetchOptions) (string, error) {
	if o.Log == nil {
		o.Log = os.Stderr
	}
	r, idx, err := readRemoteIndex(o.Remote)
	if err != nil {
		return "", err
	}
	matches := matchEntries(idx, o.Target, o.Machine)
	if len(matches) == 0 {
		return "", fmt.Errorf("no snapshot in the index matches %q (see `caravan wip list`)", o.Target)
	}
	bares := map[string]bool{}
	for _, e := range matches {
		bares[e.Bare] = true
	}
	if len(bares) > 1 {
		var names []string
		for b := range bares {
			names = append(names, b)
		}
		sort.Strings(names)
		return "", fmt.Errorf("%q matches several repos (%s); name the bare repo", o.Target, strings.Join(names, ", "))
	}
	sort.SliceStable(matches, func(i, j int) bool { return matches[i].when().After(matches[j].when()) })
	e := matches[0]

	short := strings.TrimPrefix(e.WipRef, "refs/heads/")
	dest := o.Dest
	if dest == "" {
		dest = filepath.Join("~", "caravan-wip-checkouts",
			strings.TrimSuffix(e.Bare, ".git")+"-"+strings.ReplaceAll(e.Branch, "/", "-"))
	}
	dest = manifest.ExpandPath(dest)
	if abs, err := filepath.Abs(dest); err == nil {
		dest = abs
	}
	url := r.repoURL(e.Bare)

	if _, err := os.Stat(filepath.Join(dest, ".git")); errors.Is(err, os.ErrNotExist) {
		if ents, err := os.ReadDir(dest); err == nil && len(ents) > 0 {
			return "", fmt.Errorf("%s exists and is not a git checkout; pass --dest", dest)
		}
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return "", err
		}
		if _, err := git(dest, nil, nil, "init", "-q"); err != nil {
			return "", err
		}
		if _, err := git(dest, nil, nil, "remote", "add", "origin", url); err != nil {
			return "", err
		}
	} else {
		got, err := git(dest, nil, nil, "remote", "get-url", "origin")
		if err != nil || strings.TrimSpace(got) != url {
			return "", fmt.Errorf("%s is a checkout of %q, not %s; pass --dest", dest, strings.TrimSpace(got), url)
		}
		if !o.Force {
			if st, _ := git(dest, nil, nil, "status", "--porcelain"); strings.TrimSpace(st) != "" {
				return "", fmt.Errorf("%s has uncommitted changes; commit them or pass --force", dest)
			}
			if n, err := git(dest, nil, nil, "rev-list", "--count", "HEAD", "--not", "--remotes"); err == nil && strings.TrimSpace(n) != "0" {
				return "", fmt.Errorf("%s has %s local commit(s) not in any snapshot; push them or pass --force", dest, strings.TrimSpace(n))
			}
		}
	}

	fmt.Fprintf(o.Log, "wip: fetching %s %s (%s, %s)\n", e.Bare, short, e.Machine, e.Time)
	tracking := "refs/remotes/origin/" + short
	if _, err := git(dest, nil, nil, "fetch", "-q", "--no-tags", "origin",
		"+"+e.WipRef+":"+tracking,
		"+"+e.LocalRefPrefix+"*:refs/remotes/origin/"+strings.TrimPrefix(e.LocalRefPrefix, "refs/heads/")+"*",
	); err != nil {
		return "", err
	}
	args := []string{"checkout", "-q"}
	if o.Force {
		args = append(args, "-f")
	}
	args = append(args, "-B", short, tracking)
	if _, err := git(dest, nil, nil, args...); err != nil {
		return "", err
	}
	return dest, nil
}
