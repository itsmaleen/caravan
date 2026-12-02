package wip

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SafetyExcludes are never snapshotted, gitignored or not. Each is a glob on
// the base name, except ".caravan/", which is a directory at any depth.
var SafetyExcludes = []string{
	".env", ".env.*", "*.pem", "*.key", "*.p12", "id_rsa*", "id_ed25519*",
	".netrc", "credentials*.json", "*.sqlite*", ".caravan/",
}

// Options configures one snapshot run.
type Options struct {
	Remote       string
	Roots        []string
	MaxFileBytes int64
	Excludes     []string // extra globs from [wip].exclude
	Machine      string
	DryRun       bool
	Out, Err     io.Writer
	Now          func() time.Time
}

// Summary counts the outcomes of one run.
type Summary struct {
	Repos, Pushed, Unchanged, Failed int
}

// AllFailed reports whether every repo found failed (the only non-zero exit).
func (s Summary) AllFailed() bool { return s.Repos > 0 && s.Failed == s.Repos }

type repoResult struct {
	top     string
	status  string // pushed | unchanged | would push
	entry   IndexEntry
	state   RepoState
	dropped []string
}

// Snapshot finds every repo under the roots, builds a WIP commit for each
// without touching HEAD, the index, the working tree or the stash, and
// force-pushes it (plus every local branch) to that repo's private bare repo.
func Snapshot(o Options) (Summary, error) {
	var sum Summary
	if o.Out == nil {
		o.Out = os.Stdout
	}
	if o.Err == nil {
		o.Err = os.Stderr
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Machine == "" {
		o.Machine = Machine()
	}
	if o.MaxFileBytes <= 0 {
		o.MaxFileBytes = 20 * 1024 * 1024
	}
	start := o.Now()
	r, err := parseRemote(o.Remote)
	if err != nil {
		return sum, err
	}
	unlock, err := lock()
	if err != nil {
		return sum, err
	}
	defer unlock()
	st, err := LoadState()
	if err != nil {
		return sum, err
	}

	repos, warnings := discover(o.Roots)
	for _, w := range warnings {
		fmt.Fprintf(o.Err, "wip: warning: %s\n", w)
	}
	if len(repos) == 0 {
		fmt.Fprintln(o.Out, "wip: no git repos found under roots")
	}

	ensured := map[string]bool{}
	var pushed []*repoResult
	for _, dir := range repos {
		sum.Repos++
		res, err := snapshotRepo(dir, o, r, st, ensured)
		if err != nil {
			sum.Failed++
			fmt.Fprintf(o.Out, "✗ %s  %v\n", tildePath(dir), err)
			continue
		}
		detail := ""
		if len(res.dropped) > 0 {
			detail = fmt.Sprintf(", %d dropped", len(res.dropped))
		}
		switch res.status {
		case "unchanged":
			sum.Unchanged++
			fmt.Fprintf(o.Out, "- %s  unchanged\n", tildePath(res.top))
		default:
			unp := "no upstream"
			if res.entry.Unpushed != nil {
				unp = fmt.Sprintf("%d unpushed", *res.entry.Unpushed)
			}
			fmt.Fprintf(o.Out, "✓ %s  %s %s → %s (%d dirty, %s%s)\n", tildePath(res.top), res.status,
				res.entry.Bare, strings.TrimPrefix(res.entry.WipRef, "refs/heads/"), res.entry.Dirty, unp, detail)
			if res.status == "pushed" {
				sum.Pushed++
				pushed = append(pushed, res)
			}
		}
		for _, d := range res.dropped {
			fmt.Fprintf(o.Err, "    left out: %s\n", d)
		}
	}

	now := o.Now()
	indexOK := true
	if !o.DryRun && len(pushed) > 0 {
		if err := updateIndex(r, pushed, now, o.Err); err != nil {
			indexOK = false
			fmt.Fprintf(o.Out, "✗ index.json  %v\n", err)
			// The pushes landed but nothing points at them; count them as
			// failed and leave their state alone so the next run retries.
			sum.Failed += len(pushed)
			sum.Pushed -= len(pushed)
		} else {
			for _, p := range pushed {
				st.Repos[p.top] = p.state
			}
		}
	}

	if !o.DryRun {
		st.LastRun = now.UnixNano()
		if indexOK && sum.Repos > 0 && sum.Failed < sum.Repos {
			st.LastSuccess = now.UnixNano()
		}
		if err := saveState(st); err != nil {
			fmt.Fprintf(o.Err, "wip: warning: saving state: %v\n", err)
		}
	}
	verb := "pushed"
	if o.DryRun {
		verb = "would push"
	}
	fmt.Fprintf(o.Out, "wip: %d repos — %s %d, unchanged %d, failed %d (took %s)\n",
		sum.Repos, verb, sum.Pushed, sum.Unchanged, sum.Failed, o.Now().Sub(start).Round(time.Millisecond))
	return sum, nil
}

func updateIndex(r *remote, pushed []*repoResult, now time.Time, errw io.Writer) error {
	data, err := r.readIndex()
	if err != nil {
		return err
	}
	idx, perr := parseIndex(data)
	if perr != nil {
		fmt.Fprintf(errw, "wip: warning: remote %v; starting a new index\n", perr)
		idx = &Index{Version: 1}
	}
	var updates []IndexEntry
	for _, p := range pushed {
		updates = append(updates, p.entry)
	}
	merged := mergeIndex(idx, updates, now)
	out, err := jsonIndent(merged)
	if err != nil {
		return err
	}
	return r.writeIndex(out)
}

func snapshotRepo(dir string, o Options, r *remote, st *State, ensured map[string]bool) (*repoResult, error) {
	out, err := git(dir, nil, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	top := strings.TrimSpace(out)
	if top == "" {
		return nil, errors.New("not a working tree")
	}
	common, err := git(top, nil, nil, "rev-parse", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	common = strings.TrimSpace(common)
	if !filepath.IsAbs(common) {
		common = filepath.Join(top, common)
	}

	head := ""
	if out, err := git(top, nil, nil, "rev-parse", "-q", "--verify", "HEAD^{commit}"); err == nil {
		head = strings.TrimSpace(out)
	}
	branch := "detached"
	if out, err := git(top, nil, nil, "symbolic-ref", "-q", "--short", "HEAD"); err == nil && strings.TrimSpace(out) != "" {
		branch = strings.TrimSpace(out)
	}
	origin := ""
	if out, err := git(top, nil, nil, "config", "--get", "remote.origin.url"); err == nil {
		origin = strings.TrimSpace(out)
	}
	bare := bareName(origin, common)
	wipRef := "refs/heads/wip/" + o.Machine + "/" + refSafe(filepath.Base(top)) + "/" + branch
	if _, err := git(top, nil, nil, "check-ref-format", wipRef); err != nil {
		return nil, fmt.Errorf("cannot name a wip ref for branch %q: %s", branch, wipRef)
	}
	localPrefix := "refs/heads/local/" + o.Machine + "/"

	tree, dropped, err := buildTree(top, head, o)
	if err != nil {
		return nil, err
	}
	branches, err := git(top, nil, nil, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/")
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	for _, s := range []string{r.repoURL(bare), wipRef, tree, head, branches} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	fp := hex.EncodeToString(h.Sum(nil))
	if prev, ok := st.Repos[top]; ok && prev.Fingerprint == fp {
		return &repoResult{top: top, status: "unchanged"}, nil
	}

	now := o.Now()
	msg := fmt.Sprintf("caravan wip %s %s %s %s", o.Machine, tildePath(top), branch, now.Format(time.RFC3339))
	args := []string{"commit-tree", "--no-gpg-sign", tree}
	if head != "" {
		args = append(args, "-p", head)
	}
	args = append(args, "-m", msg)
	ident := []string{
		"GIT_AUTHOR_NAME=caravan wip", "GIT_AUTHOR_EMAIL=caravan-wip@" + o.Machine,
		"GIT_COMMITTER_NAME=caravan wip", "GIT_COMMITTER_EMAIL=caravan-wip@" + o.Machine,
	}
	out, err = git(top, nil, ident, args...)
	if err != nil {
		return nil, err
	}
	commit := strings.TrimSpace(out)

	dirty := 0
	if head != "" {
		out, err = git(top, nil, nil, "diff-tree", "-r", "--no-renames", "--name-only", "-z", head, tree)
	} else {
		out, err = git(top, nil, nil, "ls-tree", "-r", "--name-only", "-z", tree)
	}
	if err == nil {
		dirty = len(splitNUL(out))
	}
	var unpushed *int
	if head != "" {
		if out, err := git(top, nil, nil, "rev-list", "--count", "@{u}..HEAD"); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(out)); err == nil {
				unpushed = &n
			}
		}
	}

	res := &repoResult{
		top:     top,
		status:  "would push",
		dropped: dropped,
		entry: IndexEntry{
			Machine: o.Machine, Path: tildePath(top), Bare: bare, Origin: stripCreds(origin),
			Branch: branch, Head: head, Snapshot: commit, WipRef: wipRef, LocalRefPrefix: localPrefix,
			Dirty: dirty, Unpushed: unpushed, Dropped: len(dropped), Time: now.UTC().Format(time.RFC3339),
		},
		state: RepoState{Fingerprint: fp, Snapshot: commit, Bare: bare, WipRef: wipRef, Time: now.UnixNano()},
	}
	if o.DryRun {
		return res, nil
	}

	if !ensured[bare] {
		if err := r.ensureBare(bare); err != nil {
			return nil, fmt.Errorf("creating %s: %w", bare, err)
		}
		ensured[bare] = true
	}
	// Push to the URL, never a named remote, and only these refspecs: no
	// configured remote, push default, tags or submodule recursion can widen
	// it. --no-verify: pre-push hooks guard real remotes, not this one.
	_, err = git(top, nil, nil,
		"-c", "push.recurseSubmodules=no", "-c", "push.followTags=false",
		"push", "--quiet", "--no-verify", "--no-follow-tags", "--recurse-submodules=no",
		r.repoURL(bare),
		"+"+commit+":"+wipRef,
		"+refs/heads/*:"+localPrefix+"*",
	)
	if err != nil {
		return nil, err
	}
	res.status = "pushed"
	return res, nil
}

// buildTree writes a tree of the working tree as `git add -A` would stage it,
// using a throwaway index. The real index is copied as the starting point when
// there is one (it keeps stat data, so unchanged files are not re-hashed, and
// keeps skip-worktree bits so a sparse checkout is not read as mass deletion);
// otherwise HEAD is read in. Returns the tree and the paths left out.
func buildTree(top, head string, o Options) (string, []string, error) {
	tmp, err := os.MkdirTemp("", "caravan-wip-*")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(tmp)
	idx := filepath.Join(tmp, "index")
	env := []string{"GIT_INDEX_FILE=" + idx}

	seed := func(copyReal bool) error {
		_ = os.Remove(idx)
		if copyReal {
			p, err := git(top, nil, nil, "rev-parse", "--git-path", "index")
			if err == nil {
				p = strings.TrimSpace(p)
				if !filepath.IsAbs(p) {
					p = filepath.Join(top, p)
				}
				if data, err := os.ReadFile(p); err == nil {
					return os.WriteFile(idx, data, 0o600)
				}
			}
		}
		if head != "" {
			_, err := git(top, nil, env, "read-tree", head)
			return err
		}
		_, err := git(top, nil, env, "read-tree", "--empty")
		return err
	}

	addArgs := []string{"add", "-A", "--ignore-errors", "--", "."}
	for _, g := range append(append([]string{}, SafetyExcludes...), o.Excludes...) {
		addArgs = append(addArgs, excludePathspecs(g)...)
	}
	var addErr error
	var preDropped []string
	for _, copyReal := range []bool{true, false} {
		if err := seed(copyReal); err != nil {
			addErr = err
			continue
		}
		args := addArgs
		preDropped = nil
		// Leave big new/modified files out before hashing them, so a 2 GB
		// video is never read, let alone written into .git/objects. (Past
		// 2000 of them the argv gets long; dropUnwanted still catches them.)
		if big := bigFiles(top, env, o.MaxFileBytes); len(big) <= 2000 {
			for _, p := range big {
				args = append(args, ":(exclude,literal)"+p)
			}
			preDropped = big
		}
		if _, addErr = git(top, nil, env, args...); addErr == nil {
			break
		}
	}
	if addErr != nil {
		return "", nil, addErr
	}

	reset, err := dropUnwanted(top, head, env, o)
	if err != nil {
		return "", nil, err
	}
	dropped := append(preDropped, reset...)
	sort.Strings(dropped)
	dropped = slices.Compact(dropped)
	out, err := git(top, nil, env, "write-tree")
	if err != nil {
		return "", nil, err
	}
	return strings.TrimSpace(out), dropped, nil
}

// excludePathspecs turns one exclude glob into git exclude pathspecs. A glob
// without "/" matches a base name (or a directory name) at any depth.
func excludePathspecs(g string) []string {
	if dir, ok := strings.CutSuffix(g, "/"); ok {
		return []string{":(exclude,glob)**/" + dir + "/**"}
	}
	if strings.Contains(g, "/") {
		return []string{":(exclude,glob)" + g, ":(exclude,glob)" + g + "/**"}
	}
	return []string{":(exclude,glob)**/" + g, ":(exclude,glob)**/" + g + "/**"}
}

// isExcluded mirrors excludePathspecs in Go, for the check after `add -A`.
func isExcluded(p string, user []string) bool {
	segs := strings.Split(p, "/")
	for _, g := range append(append([]string{}, SafetyExcludes...), user...) {
		if dir, ok := strings.CutSuffix(g, "/"); ok {
			for _, s := range segs[:len(segs)-1] {
				if m, _ := path.Match(dir, s); m {
					return true
				}
			}
			continue
		}
		if strings.Contains(g, "/") {
			if m, _ := path.Match(g, p); m {
				return true
			}
			for i := 1; i < len(segs); i++ {
				if m, _ := path.Match(g, strings.Join(segs[:i], "/")); m {
					return true
				}
			}
			continue
		}
		for _, s := range segs {
			if m, _ := path.Match(g, s); m {
				return true
			}
		}
	}
	return false
}

// bigFiles lists untracked (not ignored) and modified files over max bytes.
func bigFiles(top string, env []string, max int64) []string {
	out, err := git(top, nil, env, "ls-files", "-z", "-o", "-m", "--exclude-standard")
	if err != nil {
		return nil
	}
	var big []string
	for _, p := range splitNUL(out) {
		fi, err := os.Lstat(filepath.Join(top, filepath.FromSlash(p)))
		if err == nil && fi.Mode().IsRegular() && fi.Size() > max {
			big = append(big, p)
		}
	}
	return big
}

type change struct {
	path, mode, sha string
}

// dropUnwanted puts every changed entry that is excluded or too big back to
// its HEAD state (or removes it when HEAD lacks it). Returns what it reset.
func dropUnwanted(top, head string, env []string, o Options) ([]string, error) {
	var changes []change
	if head != "" {
		out, err := git(top, nil, env, "diff-index", "--cached", "--no-renames", "-z", "-r", head)
		if err != nil {
			return nil, err
		}
		f := splitNUL(out)
		for i := 0; i+1 < len(f); i += 2 {
			meta := strings.Fields(strings.TrimPrefix(f[i], ":"))
			if len(meta) < 5 || strings.HasPrefix(meta[4], "D") {
				continue
			}
			changes = append(changes, change{path: f[i+1], mode: meta[1], sha: meta[3]})
		}
	} else {
		out, err := git(top, nil, env, "ls-files", "-s", "-z")
		if err != nil {
			return nil, err
		}
		for _, rec := range splitNUL(out) {
			meta, p, ok := strings.Cut(rec, "\t")
			mf := strings.Fields(meta)
			if !ok || len(mf) < 2 {
				continue
			}
			changes = append(changes, change{path: p, mode: mf[0], sha: mf[1]})
		}
	}

	var reset []string
	var sized []change
	for _, c := range changes {
		switch {
		case isExcluded(c.path, o.Excludes):
			reset = append(reset, c.path)
		case c.mode != "160000":
			sized = append(sized, c)
		}
	}
	if len(sized) > 0 {
		var in bytes.Buffer
		for _, c := range sized {
			in.WriteString(c.sha + "\n")
		}
		out, err := git(top, in.Bytes(), nil, "cat-file", "--batch-check=%(objectsize)")
		if err != nil {
			return nil, err
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		for i, c := range sized {
			if i >= len(lines) {
				break
			}
			if n, err := strconv.ParseInt(strings.TrimSpace(lines[i]), 10, 64); err == nil && n > o.MaxFileBytes {
				reset = append(reset, c.path)
			}
		}
	}
	if len(reset) == 0 {
		return nil, nil
	}

	headEntries := map[string]string{}
	if head != "" {
		out, err := git(top, nil, nil, "ls-tree", "-r", "-z", "--full-tree", head)
		if err != nil {
			return nil, err
		}
		for _, rec := range splitNUL(out) {
			meta, p, ok := strings.Cut(rec, "\t")
			mf := strings.Fields(meta)
			if ok && len(mf) == 3 {
				headEntries[p] = mf[0] + " " + mf[2]
			}
		}
	}
	var in bytes.Buffer
	for _, p := range reset {
		if e, ok := headEntries[p]; ok {
			in.WriteString(e + "\t" + p + "\x00")
		} else {
			in.WriteString("0 " + strings.Repeat("0", 40) + "\t" + p + "\x00")
		}
	}
	if _, err := git(top, in.Bytes(), env, "update-index", "-z", "--index-info"); err != nil {
		return nil, err
	}
	return reset, nil
}

// bareName is "<owner>__<name>.git" from the origin URL, so every clone and
// worktree of one upstream shares a bare repo. Without an origin it falls
// back to the main worktree's directory name.
func bareName(origin, commonDir string) string {
	if origin != "" {
		u := strings.TrimSuffix(strings.TrimRight(origin, "/"), ".git")
		parts := strings.FieldsFunc(u, func(r rune) bool { return r == '/' || r == ':' || r == '\\' })
		switch {
		case len(parts) >= 2:
			return refSafe(parts[len(parts)-2]) + "__" + refSafe(parts[len(parts)-1]) + ".git"
		case len(parts) == 1:
			return refSafe(parts[0]) + ".git"
		}
	}
	base := filepath.Base(commonDir)
	if base == ".git" {
		base = filepath.Base(filepath.Dir(commonDir))
	}
	return refSafe(strings.TrimSuffix(base, ".git")) + ".git"
}

// stripCreds removes user:password from an http(s) origin before it is
// written to the shared index.
func stripCreds(origin string) string {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme == "" || u.User == nil {
		return origin
	}
	if u.Scheme == "ssh" {
		if _, hasPw := u.User.Password(); !hasPw {
			return origin
		}
	}
	u.User = nil
	return u.String()
}
