package wip

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// ── helpers ───────────────────────────────────────────────────────────────────

func setupEnv(t *testing.T) (home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	t.Setenv("CARAVAN_WIP_MACHINE", "")
	orig := StateDir
	StateDir = filepath.Join(home, "wip-state")
	t.Cleanup(func() { StateDir = orig })
	return home
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, dir, "init", "-q")
	run(t, dir, "symbolic-ref", "HEAD", "refs/heads/main")
	write(t, filepath.Join(dir, "README"), "hello\n")
	write(t, filepath.Join(dir, ".gitignore"), "ignored.log\nbuild/\n")
	run(t, dir, "add", ".")
	run(t, dir, "commit", "-qm", "init")
}

// treeDigest hashes every file (path + content + mode) under dir, skipping .git.
func treeDigest(t *testing.T, dir string) string {
	t.Helper()
	h := sha256.New()
	var paths []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".git" {
			return filepath.SkipDir
		}
		paths = append(paths, p)
		return nil
	})
	sort.Strings(paths)
	for _, p := range paths {
		fi, _ := os.Lstat(p)
		h.Write([]byte(p + fi.Mode().String() + fi.ModTime().String()))
		if fi.Mode().IsRegular() {
			b, _ := os.ReadFile(p)
			h.Write(b)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func indexBytes(t *testing.T, dir string) []byte {
	t.Helper()
	p := run(t, dir, "rev-parse", "--git-path", "index")
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func snap(t *testing.T, remoteDir string, roots []string, mut func(*Options)) (Summary, string) {
	t.Helper()
	var out, errw bytes.Buffer
	o := Options{Remote: remoteDir, Roots: roots, Machine: "testbox", Out: &out, Err: &errw, MaxFileBytes: 1024 * 1024}
	if mut != nil {
		mut(&o)
	}
	sum, err := Snapshot(o)
	if err != nil {
		t.Fatalf("Snapshot: %v\n%s%s", err, out.String(), errw.String())
	}
	return sum, out.String() + errw.String()
}

func filesAt(t *testing.T, bare, ref string) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	for _, l := range strings.Split(run(t, bare, "ls-tree", "-r", "--name-only", ref), "\n") {
		if l != "" {
			got[l] = true
		}
	}
	return got
}

func refs(t *testing.T, bare string) string {
	t.Helper()
	return run(t, bare, "for-each-ref", "--format=%(refname) %(objectname)")
}

// ── snapshot ──────────────────────────────────────────────────────────────────

func TestSnapshotLeavesRepoUntouchedAndCapturesWork(t *testing.T) {
	home := setupEnv(t)
	repo := filepath.Join(home, "code", "proj")
	newRepo(t, repo)
	run(t, repo, "remote", "add", "origin", "https://user:tok3n@github.com/acme/proj.git")

	// A stash entry, so we can see it is left alone.
	write(t, filepath.Join(repo, "README"), "stashed change\n")
	run(t, repo, "stash", "-q")

	write(t, filepath.Join(repo, "README"), "modified\n")   // modified, unstaged
	write(t, filepath.Join(repo, "staged.txt"), "staged\n") // staged new
	run(t, repo, "add", "staged.txt")
	write(t, filepath.Join(repo, "staged.txt"), "staged then edited\n")
	write(t, filepath.Join(repo, "src", "new.go"), "package x\n") // untracked
	write(t, filepath.Join(repo, "ignored.log"), "noise\n")       // gitignored
	write(t, filepath.Join(repo, "build", "out.bin"), "x\n")      // gitignored dir
	secrets := []string{
		".env", ".env.local", "conf/server.pem", "tls.key", "cert.p12", "id_rsa", "id_ed25519.pub",
		"sub/.netrc", "credentials-prod.json", "data/app.sqlite3", ".caravan/state.json", "notes.secret",
	}
	for _, s := range secrets {
		write(t, filepath.Join(repo, s), "SECRET\n")
	}
	run(t, repo, "add", "-f", ".env") // staged secret: must still be dropped
	write(t, filepath.Join(repo, "big.bin"), strings.Repeat("x", 2*1024*1024))

	headBefore := run(t, repo, "rev-parse", "HEAD")
	cachedBefore := run(t, repo, "diff", "--cached")
	statusBefore := run(t, repo, "status", "--porcelain")
	stashBefore := run(t, repo, "stash", "list")
	treeBefore := treeDigest(t, repo)
	idxBefore := indexBytes(t, repo) // last: status may refresh the index

	remoteDir := filepath.Join(home, "remote")
	sum, out := snap(t, remoteDir, []string{filepath.Join(home, "code")}, func(o *Options) {
		o.Excludes = []string{"*.secret"}
	})
	if sum.Repos != 1 || sum.Pushed != 1 || sum.Failed != 0 {
		t.Fatalf("summary %+v\n%s", sum, out)
	}

	if !bytes.Equal(indexBytes(t, repo), idxBefore) {
		t.Error("real index file bytes changed")
	}
	if got := run(t, repo, "rev-parse", "HEAD"); got != headBefore {
		t.Errorf("HEAD moved: %s → %s", headBefore, got)
	}
	if got := run(t, repo, "diff", "--cached"); got != cachedBefore {
		t.Errorf("git diff --cached changed:\n%s", got)
	}
	if got := run(t, repo, "status", "--porcelain"); got != statusBefore {
		t.Errorf("status changed:\n%s\nwas\n%s", got, statusBefore)
	}
	if got := run(t, repo, "stash", "list"); got != stashBefore {
		t.Errorf("stash changed: %q → %q", stashBefore, got)
	}
	if treeDigest(t, repo) != treeBefore {
		t.Error("working tree changed")
	}

	bare := filepath.Join(remoteDir, "acme__proj.git")
	ref := "refs/heads/wip/testbox/proj/main"
	files := filesAt(t, bare, ref)
	for _, want := range []string{"README", ".gitignore", "staged.txt", "src/new.go"} {
		if !files[want] {
			t.Errorf("snapshot missing %s (have %v)", want, files)
		}
	}
	for _, bad := range append([]string{"ignored.log", "build/out.bin", "big.bin"}, secrets...) {
		if files[bad] {
			t.Errorf("snapshot must not contain %s", bad)
		}
	}
	if got := run(t, bare, "show", ref+":README"); got != "modified" {
		t.Errorf("README in snapshot = %q, want working-tree content", got)
	}
	if got := run(t, bare, "show", ref+":staged.txt"); got != "staged then edited" {
		t.Errorf("staged.txt in snapshot = %q", got)
	}
	if got := run(t, bare, "rev-parse", ref+"^"); got != headBefore {
		t.Errorf("snapshot parent = %s, want HEAD %s", got, headBefore)
	}
	if msg := run(t, bare, "log", "-1", "--format=%s", ref); !strings.HasPrefix(msg, "caravan wip testbox ~/code/proj main ") {
		t.Errorf("commit message = %q", msg)
	}
	if !strings.Contains(refs(t, bare), "refs/heads/local/testbox/main "+headBefore) {
		t.Errorf("local branch not pushed:\n%s", refs(t, bare))
	}
	if !strings.Contains(out, "left out: big.bin") {
		t.Errorf("big file drop not reported:\n%s", out)
	}

	// The index names the repo, with credentials stripped from the origin.
	data, err := os.ReadFile(filepath.Join(remoteDir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "tok3n") {
		t.Error("origin credentials leaked into index.json")
	}
	idx, _ := parseIndex(data)
	if len(idx.Entries) != 1 {
		t.Fatalf("index entries = %+v", idx.Entries)
	}
	e := idx.Entries[0]
	if e.Path != "~/code/proj" || e.Bare != "acme__proj.git" || e.Branch != "main" || e.Head != headBefore || e.WipRef != ref || e.Dirty < 3 {
		t.Errorf("index entry = %+v", e)
	}
}

func TestSnapshotOnlyPushesToWipRemote(t *testing.T) {
	home := setupEnv(t)
	upstream := filepath.Join(home, "upstream.git")
	run(t, home, "init", "-q", "--bare", upstream)
	repo := filepath.Join(home, "code", "proj")
	newRepo(t, repo)
	run(t, repo, "remote", "add", "origin", upstream)
	run(t, repo, "push", "-q", "-u", "origin", "main")
	run(t, repo, "branch", "side")
	before := refs(t, upstream)
	write(t, filepath.Join(repo, "c.txt"), "c\n")
	run(t, repo, "add", "c.txt")
	run(t, repo, "commit", "-qm", "local only")
	write(t, filepath.Join(repo, "README"), "changed\n")

	sum, out := snap(t, filepath.Join(home, "remote"), []string{repo}, nil)
	if sum.Pushed != 1 {
		t.Fatalf("summary %+v\n%s", sum, out)
	}
	if got := refs(t, upstream); got != before {
		t.Errorf("origin was pushed to:\n%s\nwas\n%s", got, before)
	}
	data, _ := os.ReadFile(filepath.Join(home, "remote", "index.json"))
	idx, _ := parseIndex(data)
	if len(idx.Entries) != 1 || idx.Entries[0].Unpushed == nil || *idx.Entries[0].Unpushed != 1 {
		t.Errorf("want 1 unpushed commit in index, got %+v", idx.Entries)
	}
}

func TestWorktreeSharesBareAndUnbornHead(t *testing.T) {
	home := setupEnv(t)
	root := filepath.Join(home, "code")
	repo := filepath.Join(root, "main-repo")
	newRepo(t, repo)
	run(t, repo, "remote", "add", "origin", "git@github.com:acme/thing.git")
	wt := filepath.Join(home, "thing-wt")
	run(t, repo, "worktree", "add", "-q", "-b", "feature/x", wt)
	write(t, filepath.Join(wt, "wt-only.txt"), "from the worktree\n")

	unborn := filepath.Join(root, "group", "fresh")
	if err := os.MkdirAll(unborn, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, unborn, "init", "-q")
	run(t, unborn, "symbolic-ref", "HEAD", "refs/heads/trunk")
	write(t, filepath.Join(unborn, "first.txt"), "first\n")
	write(t, filepath.Join(unborn, ".env"), "SECRET\n")

	// node_modules and hidden dirs are not searched.
	newRepo(t, filepath.Join(root, "node_modules", "dep"))
	newRepo(t, filepath.Join(root, ".hidden", "repo"))

	remoteDir := filepath.Join(home, "remote")
	sum, out := snap(t, remoteDir, []string{root, wt}, nil)
	if sum.Repos != 3 || sum.Pushed != 3 {
		t.Fatalf("want 3 repos pushed, got %+v\n%s", sum, out)
	}

	bare := filepath.Join(remoteDir, "acme__thing.git")
	r := refs(t, bare)
	for _, want := range []string{
		"refs/heads/wip/testbox/main-repo/main ",
		"refs/heads/wip/testbox/thing-wt/feature/x ",
		"refs/heads/local/testbox/main ",
		"refs/heads/local/testbox/feature/x ",
	} {
		if !strings.Contains(r, want) {
			t.Errorf("shared bare missing %s:\n%s", want, r)
		}
	}
	if !filesAt(t, bare, "refs/heads/wip/testbox/thing-wt/feature/x")["wt-only.txt"] {
		t.Error("worktree snapshot lacks its untracked file")
	}

	freshBare := filepath.Join(remoteDir, "fresh.git")
	ref := "refs/heads/wip/testbox/fresh/trunk"
	files := filesAt(t, freshBare, ref)
	if !files["first.txt"] || files[".env"] {
		t.Errorf("unborn snapshot files = %v", files)
	}
	if _, err := exec.Command("git", "-C", freshBare, "rev-parse", "-q", "--verify", ref+"^").Output(); err == nil {
		t.Error("unborn snapshot should have no parent")
	}
	if got := run(t, unborn, "status", "--porcelain"); !strings.Contains(got, "?? first.txt") {
		t.Errorf("unborn repo index was touched: %q", got)
	}

	// Second run: nothing changed, nothing pushed.
	before := refs(t, bare) + refs(t, freshBare)
	idxBefore, _ := os.ReadFile(filepath.Join(remoteDir, "index.json"))
	sum, out = snap(t, remoteDir, []string{root, wt}, nil)
	if sum.Pushed != 0 || sum.Unchanged != 3 {
		t.Fatalf("second run should push nothing, got %+v\n%s", sum, out)
	}
	if after := refs(t, bare) + refs(t, freshBare); after != before {
		t.Errorf("refs moved on an unchanged run")
	}
	if idxAfter, _ := os.ReadFile(filepath.Join(remoteDir, "index.json")); !bytes.Equal(idxBefore, idxAfter) {
		t.Error("index.json rewritten on an unchanged run")
	}

	// A new local branch counts as a change.
	run(t, repo, "branch", "spike")
	sum, _ = snap(t, remoteDir, []string{root, wt}, nil)
	if sum.Pushed == 0 || !strings.Contains(refs(t, bare), "refs/heads/local/testbox/spike ") {
		t.Errorf("new branch not pushed: %+v\n%s", sum, refs(t, bare))
	}
}

func TestIndexMergeKeepsOtherMachines(t *testing.T) {
	home := setupEnv(t)
	remoteDir := filepath.Join(home, "remote")
	other := Index{Version: 1, Entries: []IndexEntry{{
		Machine: "desktop", Path: "~/code/proj", Bare: "acme__proj.git", Branch: "main",
		Snapshot: "abc", WipRef: "refs/heads/wip/desktop/proj/main", Time: "2026-01-01T00:00:00Z",
	}}}
	b, _ := json.Marshal(other)
	write(t, filepath.Join(remoteDir, "index.json"), string(b))

	repo := filepath.Join(home, "code", "proj")
	newRepo(t, repo)
	run(t, repo, "remote", "add", "origin", "https://github.com/acme/proj")
	snap(t, remoteDir, []string{repo}, nil)

	data, _ := os.ReadFile(filepath.Join(remoteDir, "index.json"))
	idx, err := parseIndex(data)
	if err != nil {
		t.Fatal(err)
	}
	machines := map[string]bool{}
	for _, e := range idx.Entries {
		machines[e.Machine] = true
	}
	if !machines["desktop"] || !machines["testbox"] || len(idx.Entries) != 2 {
		t.Errorf("merge lost entries: %+v", idx.Entries)
	}

	// Same machine + path replaces, never duplicates.
	write(t, filepath.Join(repo, "README"), "again\n")
	snap(t, remoteDir, []string{repo}, nil)
	data, _ = os.ReadFile(filepath.Join(remoteDir, "index.json"))
	idx, _ = parseIndex(data)
	if len(idx.Entries) != 2 {
		t.Errorf("want 2 entries after re-snapshot, got %+v", idx.Entries)
	}
}

func TestOneRepoFailingDoesNotStopOthers(t *testing.T) {
	home := setupEnv(t)
	root := filepath.Join(home, "code")
	newRepo(t, filepath.Join(root, "good"))
	broken := filepath.Join(root, "broken")
	write(t, filepath.Join(broken, ".git"), "gitdir: /nonexistent/worktree\n")

	sum, out := snap(t, filepath.Join(home, "remote"), []string{root}, nil)
	if sum.Repos != 2 || sum.Pushed != 1 || sum.Failed != 1 || sum.AllFailed() {
		t.Fatalf("summary %+v\n%s", sum, out)
	}
	if !strings.Contains(out, "✗ ~/code/broken") {
		t.Errorf("no failure line for the broken repo:\n%s", out)
	}

	// Unreachable remote: every repo fails → AllFailed.
	sum, _ = snap(t, "/proc/nonexistent/remote", []string{filepath.Join(root, "good")}, nil)
	if !sum.AllFailed() {
		t.Errorf("unwritable remote should fail every repo: %+v", sum)
	}
	st, _ := LoadState()
	if st.LastSuccess == 0 {
		t.Error("earlier good run should have recorded lastSuccess")
	}
}

func TestDryRunPushesNothing(t *testing.T) {
	home := setupEnv(t)
	repo := filepath.Join(home, "proj")
	newRepo(t, repo)
	remoteDir := filepath.Join(home, "remote")
	sum, out := snap(t, remoteDir, []string{repo}, func(o *Options) { o.DryRun = true })
	if sum.Repos != 1 || sum.Failed != 0 || !strings.Contains(out, "would push") {
		t.Fatalf("summary %+v\n%s", sum, out)
	}
	if _, err := os.Stat(remoteDir); err == nil {
		t.Error("dry run created the remote")
	}
}

// ── fetch / list ──────────────────────────────────────────────────────────────

func TestFetchChecksOutSnapshot(t *testing.T) {
	home := setupEnv(t)
	repo := filepath.Join(home, "kahlo-wt-share")
	newRepo(t, repo)
	run(t, repo, "remote", "add", "origin", "git@github.com:third/kahlo.git")
	write(t, filepath.Join(repo, "README"), "wip edit\n")
	write(t, filepath.Join(repo, "notes.md"), "untracked notes\n")
	remoteDir := filepath.Join(home, "remote")
	snap(t, remoteDir, []string{repo}, nil)

	var log bytes.Buffer
	dest, err := Fetch(FetchOptions{Remote: remoteDir, Target: "~/kahlo-wt-share", Log: &log})
	if err != nil {
		t.Fatalf("Fetch: %v\n%s", err, log.String())
	}
	if want := filepath.Join(home, "caravan-wip-checkouts", "third__kahlo-main"); dest != want {
		t.Errorf("dest = %s, want %s", dest, want)
	}
	for f, want := range map[string]string{"README": "wip edit\n", "notes.md": "untracked notes\n"} {
		got, _ := os.ReadFile(filepath.Join(dest, f))
		if string(got) != want {
			t.Errorf("%s = %q, want %q", f, got, want)
		}
	}
	if b := run(t, dest, "symbolic-ref", "--short", "HEAD"); b != "wip/testbox/kahlo-wt-share/main" {
		t.Errorf("checked-out branch = %s", b)
	}

	// Newer snapshot, fetched again by bare name and absolute path.
	write(t, filepath.Join(repo, "README"), "newer edit\n")
	snap(t, remoteDir, []string{repo}, nil)
	for _, target := range []string{"third__kahlo", repo} {
		if _, err := Fetch(FetchOptions{Remote: remoteDir, Target: target, Machine: "testbox", Log: &log}); err != nil {
			t.Fatalf("re-fetch %s: %v", target, err)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "README")); string(got) != "newer edit\n" {
		t.Errorf("re-fetch README = %q", got)
	}

	// Local edits in the checkout are not clobbered without --force.
	write(t, filepath.Join(dest, "README"), "agent edit\n")
	if _, err := Fetch(FetchOptions{Remote: remoteDir, Target: "third__kahlo", Log: &log}); err == nil {
		t.Error("fetch over a dirty checkout should refuse")
	}
	if _, err := Fetch(FetchOptions{Remote: remoteDir, Target: "third__kahlo", Force: true, Log: &log}); err != nil {
		t.Errorf("--force fetch: %v", err)
	}
	if _, err := Fetch(FetchOptions{Remote: remoteDir, Target: "nope", Log: &log}); err == nil {
		t.Error("unknown target should error")
	}

	var listOut bytes.Buffer
	if err := List(remoteDir, false, &listOut, time.Now()); err != nil || !strings.Contains(listOut.String(), "~/kahlo-wt-share") {
		t.Errorf("list: %v\n%s", err, listOut.String())
	}
	listOut.Reset()
	if err := List(remoteDir, true, &listOut, time.Now()); err != nil || !json.Valid(listOut.Bytes()) {
		t.Errorf("list --json: %v\n%s", err, listOut.String())
	}
}

// ── pure helpers ──────────────────────────────────────────────────────────────

func TestBareName(t *testing.T) {
	cases := map[string]string{
		"git@github.com:owner/name.git":          "owner__name.git",
		"https://github.com/owner/name":          "owner__name.git",
		"https://tok@github.com/owner/name.git/": "owner__name.git",
		"ssh://git@host:22/team/sub/repo.git":    "sub__repo.git",
		"/srv/repos/thing":                       "repos__thing.git",
	}
	for origin, want := range cases {
		if got := bareName(origin, "/x/.git"); got != want {
			t.Errorf("bareName(%q) = %q, want %q", origin, got, want)
		}
	}
	if got := bareName("", "/home/u/code/myrepo/.git"); got != "myrepo.git" {
		t.Errorf("fallback = %q", got)
	}
}

func TestIsExcluded(t *testing.T) {
	yes := []string{".env", "a/.env", ".env.production", "k/server.pem", "x.key", "id_rsa", "id_ed25519.pub",
		".netrc", "credentials.json", "credentials-x.json", "db.sqlite", "db.sqlite3-wal", ".caravan/x", "a/.caravan/b/c", "p/q.secret", "vendor/big/file"}
	no := []string{"env", "src/main.go", "keys.go", "credentials.yaml", ".caravan", "README"}
	user := []string{"*.secret", "vendor/big"}
	for _, p := range yes {
		if !isExcluded(p, user) {
			t.Errorf("%s should be excluded", p)
		}
	}
	for _, p := range no {
		if isExcluded(p, user) {
			t.Errorf("%s should not be excluded", p)
		}
	}
}

func TestStripCreds(t *testing.T) {
	if got := stripCreds("https://user:pw@github.com/a/b.git"); got != "https://github.com/a/b.git" {
		t.Errorf("got %q", got)
	}
	if got := stripCreds("git@github.com:a/b.git"); got != "git@github.com:a/b.git" {
		t.Errorf("got %q", got)
	}
}

func TestRemoteURLs(t *testing.T) {
	r, err := parseRemote("m@mini.ts.net:~/caravan-wip")
	if err != nil {
		t.Fatal(err)
	}
	if got := r.repoURL("a__b.git"); got != "m@mini.ts.net:caravan-wip/a__b.git" {
		t.Errorf("repoURL = %q", got)
	}
	if got := r.shellDir(); got != `"$HOME/caravan-wip"` {
		t.Errorf("shellDir = %q", got)
	}
	if r, _ := parseRemote("/srv/wip"); !r.local {
		t.Error("absolute path should be a local remote")
	}
	if _, err := parseRemote("host:dir$(rm -rf ~)"); err == nil {
		t.Error("shell metacharacters in the remote dir must be rejected")
	}
}

func TestMachineName(t *testing.T) {
	t.Setenv("CARAVAN_WIP_MACHINE", "Marlins-MacBook-Pro.local")
	if got := Machine(); got != "marlins-macbook-pro.local" {
		t.Errorf("override = %q", got)
	}
	t.Setenv("CARAVAN_WIP_MACHINE", "")
	if got := Machine(); got == "" || strings.Contains(got, ".") || got != strings.ToLower(got) {
		t.Errorf("Machine() = %q, want short lowercase hostname", got)
	}
}
