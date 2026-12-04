package syncengine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"caravan/internal/buildinfo"
)

// transportKind identifies the transfer mechanism.
type transportKind int

const (
	transportSSH   transportKind = iota
	transportLocal               // local:<abs-path> — no ssh, direct FS ops
)

// RemoteConn describes and operates on one side of a sync pair.
type RemoteConn struct {
	Kind transportKind
	Host string // SSH: user@host; Local: ""
	Root string // absolute-ish remote root path (may start with ~)
	Name string // sync entry name; keys the per-entry ssh ControlPath
}

// ParseRemote parses a remote spec into a RemoteConn.
//
//   - "local:<abs-path>"  → local transport, useful for mounted volumes and tests
//   - "user@host:path"    → SSH transport
func ParseRemote(spec string) (*RemoteConn, error) {
	if strings.HasPrefix(spec, "local:") {
		root := spec[len("local:"):]
		if root == "" {
			return nil, fmt.Errorf("remote spec %q: local: requires a path", spec)
		}
		return &RemoteConn{Kind: transportLocal, Root: root}, nil
	}

	// Expect user@host:path or host:path
	idx := strings.LastIndex(spec, ":")
	if idx < 0 {
		return nil, fmt.Errorf("remote spec %q: expected user@host:path or local:<path>", spec)
	}
	host := spec[:idx]
	path := spec[idx+1:]
	if host == "" || path == "" {
		return nil, fmt.Errorf("remote spec %q: host and path must be non-empty", spec)
	}
	return &RemoteConn{Kind: transportSSH, Host: host, Root: path}, nil
}

// sockDir is a per-user directory for ssh ControlMaster sockets, kept out of
// world-writable /tmp root so another local user cannot pre-bind a predictable
// socket path and hijack the ssh mux (which speaks an unauthenticated protocol).
// Kept short (under /tmp, not the long macOS $TMPDIR) so the expanded socket path
// stays under the ~104-char unix limit. This only returns the path;
// EnsureSecureSockDir is the fail-closed gate callers must run first.
func sockDir() string {
	return filepath.Join("/tmp", fmt.Sprintf("caravan-%d", os.Getuid()))
}

// ensureSecureSockDir creates the socket dir 0700 and then *verifies* it is a
// real directory we own at exactly mode 0700, returning an error otherwise. It
// is fail-closed by design: MkdirAll happily accepts a dir another user
// pre-created, and Chmod cannot tighten a dir we do not own, so without this
// check ssh would route through an attacker-controlled, unauthenticated mux
// socket — worse than refusing to sync. Every entry point that opens an ssh
// ControlMaster (sync, doctor) must call this before the first op.
func EnsureSecureSockDir() error {
	dir := sockDir()
	_ = os.MkdirAll(dir, 0o700)
	_ = os.Chmod(dir, 0o700)
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("ssh control-socket dir %s: %w", dir, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		return fmt.Errorf("ssh control-socket dir %s is not a private (0700) directory; refusing to use it", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("ssh control-socket dir %s is owned by uid %d, not you; refusing to use it", dir, st.Uid)
	}
	return nil
}

// entryKey is a stable, collision-resistant digest of a sync entry's unique name,
// giving each entry its own ControlPath without exceeding the ~104-char
// unix-socket path limit. SHA-256 (truncated), not a 32-bit hash: distinct
// entries must never collide onto one socket, or one entry's closeMaster would
// tear down another entry's master.
func entryKey(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:8])
}

// controlPath is the ssh ControlMaster socket for THIS process and THIS sync
// entry. It embeds the pid — so a restart, or another caravan process, can
// neither inherit nor disturb this master — and a digest of the entry's UNIQUE
// NAME, so two entries never share a master even when they target the same remote
// (the manifest guarantees unique names, not unique remotes). It ends in ssh's
// %C token (a fixed 40-char hash of the connection tuple) rather than %r@%h-%p,
// so the *expanded* path is bounded regardless of how long the user/host are and
// cannot overrun the ~104-char unix-socket limit. Lives under the 0700 sockDir.
func (r *RemoteConn) controlPath() string {
	return filepath.Join(sockDir(), fmt.Sprintf("s-%d-%s-%%C", os.Getpid(), entryKey(r.Name)))
}

// sshBaseArgs are the options applied to every ssh invocation, given the caller's
// per-entry controlPath. ControlMaster multiplexing means the first call opens a
// master connection that subsequent calls (scans, transfers, deletes) reuse.
//
// Keepalive is essential, not optional. Without ServerAliveInterval a half-open
// TCP connection — the normal aftermath of a laptop sleeping or tailscale
// re-keying — leaves an ssh read() blocking FOREVER, and a single half-open
// master silently freezes the whole watch loop until the process is killed
// (observed 2026-08-13: a 7-hour stall after the Mac slept). With these set, ssh
// detects a dead peer in ~15s (5s × 3) and exits with an error the daemon's
// backoff/retry already handles; the master self-recycles because the option
// applies to the master connection too.
func sshBaseArgs(controlPath string) []string {
	return []string{
		"-o", "BatchMode=yes",
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + controlPath,
		"-o", "ControlPersist=60s",
		"-o", "ServerAliveInterval=5",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=10",
	}
}

// sshCommand builds an ssh exec.Cmd running remoteCmd against this entry's host.
// scanTimeout bounds one point-in-time remote scan (a var so tests can shrink it).
var scanTimeout = 10 * time.Minute

func (r *RemoteConn) sshCommand(remoteCmd string) *exec.Cmd {
	args := append(sshBaseArgs(r.controlPath()), r.Host, remoteCmd)
	return exec.Command("ssh", args...)
}

// sshCommandContext is sshCommand bound to a context, so a caller can hard-cap a
// blocking ssh (the long-poll scan) as a backstop even if keepalive misses.
func (r *RemoteConn) sshCommandContext(ctx context.Context, remoteCmd string) *exec.Cmd {
	args := append(sshBaseArgs(r.controlPath()), r.Host, remoteCmd)
	return exec.CommandContext(ctx, "ssh", args...)
}

// closeMaster tears down THIS entry's ControlMaster via `ssh -O exit`, so the
// next ssh establishes a fresh connection. Keepalive only recycles a master a
// keepalive-aware process created; a stale master left by a pre-keepalive process
// (or wedged before its probes fired) would be *reused* by a retry or a restart,
// re-hanging immediately. Reaping it at startup and after a long-poll timeout
// closes that gap. Best-effort: "no master running" is the normal, ignored
// outcome, and the per-entry controlPath means this only touches our own master.
func (r *RemoteConn) closeMaster() {
	if r.Kind != transportSSH || r.Host == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args := append(sshBaseArgs(r.controlPath()), "-O", "exit", r.Host)
	_ = exec.CommandContext(ctx, "ssh", args...).Run()
}

// sshCarrier is the -e argument handed to rsync for this entry.
func (r *RemoteConn) sshCarrier() string {
	return "ssh " + strings.Join(sshBaseArgs(r.controlPath()), " ")
}

// --- Scan ---

// Scan returns an Entry map for the remote root, applying excludes.
// When hashFiles is true, file content hashes are computed on the remote side.
// For SSH transport it invokes `caravan scan --json` on the remote; on scan
// failure that looks like a missing binary it attempts to bootstrap the remote
// and retries once.
func (r *RemoteConn) Scan(excludes []string, hashFiles bool) (map[string]Entry, error) {
	switch r.Kind {
	case transportLocal:
		return r.scanLocal(excludes, hashFiles)
	case transportSSH:
		return r.scanSSH(excludes, hashFiles, true)
	}
	return nil, fmt.Errorf("unknown transport kind %d", r.Kind)
}

func (r *RemoteConn) scanLocal(excludes []string, hashFiles bool) (map[string]Entry, error) {
	if err := os.MkdirAll(r.Root, 0o755); err != nil {
		return nil, fmt.Errorf("local remote mkdir %s: %w", r.Root, err)
	}
	entries, _, err := ScanDir(r.Root, excludes, hashFiles)
	return entries, err
}

func (r *RemoteConn) scanSSH(excludes []string, hashFiles bool, allowBootstrap bool) (map[string]Entry, error) {
	cmd := r.buildScanCmdStr(excludes, hashFiles, "", "")

	// Hard-cap the point-in-time scan the same way waitScanSSH is capped.
	// Keepalive lives on the ControlMaster, so a passenger ssh stuck on a
	// wedged mux never trips it: the desktop spoke hung here for 13h45m
	// (2026-11-21) and again for hours (2026-12-03), freezing the whole watch
	// loop. A full scan of a large tree takes seconds, so 10 minutes only
	// fires on a real hang; then reap the master so the retry dials fresh.
	ctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
	defer cancel()
	out, err := r.sshCommandContext(ctx, cmd).Output()
	if ctx.Err() == context.DeadlineExceeded {
		r.closeMaster()
		return nil, fmt.Errorf("remote scan on %s: timed out after %s", r.Host, scanTimeout)
	}
	if err != nil {
		if allowBootstrap && looksLikeMissingBinary(err, out) {
			fmt.Fprintf(os.Stderr, "caravan: remote binary not found on %s; bootstrapping…\n", r.Host)
			if berr := r.bootstrap(); berr != nil {
				return nil, fmt.Errorf("bootstrap %s: %w", r.Host, berr)
			}
			// Also ensure the remote root exists.
			_ = r.mkdirSSH("")
			return r.scanSSH(excludes, hashFiles, false)
		}
		// Try to create the remote root if it doesn't exist and retry once.
		if allowBootstrap && looksLikeMissingDir(err, out) {
			_ = r.mkdirSSH("")
			return r.scanSSH(excludes, hashFiles, false)
		}
		return nil, fmt.Errorf("remote scan on %s: %w", r.Host, err)
	}

	var result ScanResult
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("parse remote scan: %w", err)
	}

	rememberRemoteVersion(r, result.Version)

	// Version handshake: if the remote binary is OLDER, re-push it and rescan
	// once (allowBootstrap guards against infinite recursion). Never push over
	// a newer remote: with several spokes on different versions sharing one
	// hub, "push on any difference" would swap the hub's binary back and
	// forth on every scan. Newer remotes stay compatible because new flags
	// are only sent to remotes that report the same or a newer version.
	if versionOlder(result.Version, buildinfo.Version) {
		remoteVer := result.Version
		if remoteVer == "" {
			remoteVer = "pre-0.1.1"
		}
		fmt.Fprintf(os.Stderr, "remote caravan %s is older than local %s; updating…\n", remoteVer, buildinfo.Version)
		if allowBootstrap {
			if berr := r.bootstrap(); berr != nil {
				fmt.Fprintf(os.Stderr, "caravan: version update failed: %v; proceeding\n", berr)
			} else {
				return r.scanSSH(excludes, hashFiles, false)
			}
		} else {
			fmt.Fprintf(os.Stderr, "caravan: remote version still mismatched after bootstrap; proceeding\n")
		}
	}

	if result.Entries == nil {
		result.Entries = map[string]Entry{}
	}
	return result.Entries, nil
}

// buildScanCmdStr returns the shell command string used to invoke
// `caravan scan --json [--exclude …] [--hash] [--wait <window>]` on the remote.
// window="" means no --wait flag is appended (standard point-in-time scan).
func (r *RemoteConn) buildScanCmdStr(excludes []string, hashFiles bool, window, since string) string {
	excArg := strings.Join(excludes, ",")
	remotePath := shellRemotePath(r.Root)
	var cmd string
	if excArg != "" {
		cmd = fmt.Sprintf(`%s scan --json --exclude %q %s`, RemoteBin(), excArg, remotePath)
	} else {
		cmd = fmt.Sprintf(`%s scan --json %s`, RemoteBin(), remotePath)
	}
	if hashFiles {
		cmd += " --hash"
	}
	if window != "" {
		cmd += " --wait " + window
		if since != "" {
			cmd += " --since " + since
		}
	}
	// "; exit $?" stops the remote shell from exec'ing caravan directly. If
	// caravan is then killed by a signal (macOS SIGKILLs a binary that was
	// overwritten while running), the shell reports 128+signal, which
	// looksLikeMissingBinary turns into a re-install. Exec'd directly, the
	// signal reaches ssh, which exits 255 like a network failure.
	return cmd + "; exit $?"
}

// WaitScan runs a long-poll scan on the remote side: it invokes
// `caravan scan --json --wait <window>` via SSH (or calls waitForChange
// directly for local: transport). It returns the resulting entry map, whether
// a change was detected, and any error.
//
// For SSH transport, the remote binary signals change/no-change by printing
// "changed=true" or "changed=false" to its stderr. If that line is absent
// (older remote without --wait support), WaitScan treats the result as
// changed=true (safe: the caller will run a full sync pass that no-ops if
// nothing actually changed).
func (r *RemoteConn) WaitScan(excludes []string, hashFiles bool, window time.Duration, since string) (map[string]Entry, bool, error) {
	switch r.Kind {
	case transportLocal:
		entries, changed := waitForChange(r.Root, excludes, hashFiles, window, 250*time.Millisecond, since)
		return entries, changed, nil
	case transportSSH:
		return r.waitScanSSH(excludes, hashFiles, window, since)
	}
	return nil, false, fmt.Errorf("unknown transport kind %d", r.Kind)
}

func (r *RemoteConn) waitScanSSH(excludes []string, hashFiles bool, window time.Duration, since string) (map[string]Entry, bool, error) {
	windowStr := window.Round(time.Millisecond).String()
	if !remoteAtLeastLocal(r) {
		since = "" // an older remote would reject --since
	}
	cmdStr := r.buildScanCmdStr(excludes, hashFiles, windowStr, since)

	// Hard-cap the long-poll so a hung ssh read can never freeze the watch loop
	// indefinitely. Keepalive (sshBaseArgs) is the PRIMARY defense: it kills a
	// dead peer in ~45s, and the ssh server keeps answering keepalive probes even
	// while a slow remote scan computes, so keepalive never false-fires on a
	// healthy-but-slow scan. This context is only the backstop for a non-network
	// hang, so it must stay generous enough never to trip on a legitimately slow
	// long-poll: a large or checksummed remote tree can take several full scans
	// and run well past window+60s (window itself is only ~20s). A few minutes of
	// headroom keeps a real non-network hang bounded while leaving healthy slow
	// scans alone.
	ctx, cancel := context.WithTimeout(context.Background(), window+3*time.Minute)
	defer cancel()
	cmd := r.sshCommandContext(ctx, cmdStr)
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	if err := cmd.Run(); err != nil {
		// Do NOT closeMaster here on timeout: a superseded WaitScan (left running
		// after a local change triggered an immediate sync) shares this entry's
		// master with that in-flight sync, and `ssh -O exit` would abort its
		// transfer. exec.CommandContext already killed this passenger ssh; a truly
		// half-open master is caught by keepalive (~45s), and the startup reap
		// handles a stale master on restart.
		return nil, true, fmt.Errorf("remote wait-scan on %s: %w (stderr: %s)", r.Host, err, stderrBuf.String())
	}

	// Parse change signal from stderr.
	changed := true // safe default: treat unknown as changed
	scanner := bufio.NewScanner(&stderrBuf)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "changed=true" {
			changed = true
			break
		}
		if line == "changed=false" {
			changed = false
			break
		}
	}

	var result ScanResult
	if err := json.Unmarshal(stdoutBuf.Bytes(), &result); err != nil {
		return nil, true, fmt.Errorf("parse remote wait-scan: %w", err)
	}
	if result.Entries == nil {
		result.Entries = map[string]Entry{}
	}
	return result.Entries, changed, nil
}

func looksLikeMissingBinary(err error, out []byte) bool {
	if ee, ok := err.(*exec.ExitError); ok {
		switch ee.ExitCode() {
		case 127, 126:
			return true // not found / not executable
		case 137:
			// SIGKILL on launch: on macOS, a binary overwritten in place by
			// an older caravan is killed on every run. A fresh install fixes
			// it; anything else that SIGKILLs a scan only costs one re-push.
			return true
		}
		combined := strings.ToLower(string(ee.Stderr) + string(out))
		// "flag provided but not defined": the remote binary is an older
		// version that lacks a flag we now send (e.g. --hash) — it needs the
		// same re-push as a missing binary, and the version handshake can't
		// catch this case because the scan never succeeds.
		return strings.Contains(combined, "not found") ||
			strings.Contains(combined, "no such file") ||
			strings.Contains(combined, "flag provided but not defined")
	}
	return false
}

func looksLikeMissingDir(err error, _ []byte) bool {
	if ee, ok := err.(*exec.ExitError); ok {
		combined := strings.ToLower(string(ee.Stderr))
		return strings.Contains(combined, "no such file") || strings.Contains(combined, "not a directory") || ee.ExitCode() == 1
	}
	return false
}

// bootstrap copies the current executable to RemoteBin() on the remote.
func (r *RemoteConn) bootstrap() error {
	// Verify architecture matches.
	uname, err := r.sshCommand("uname -sm").Output()
	if err != nil {
		return fmt.Errorf("uname check: %w", err)
	}
	localPlatform := localUnameSM()
	remotePlatform := strings.TrimSpace(string(uname))
	if !strings.EqualFold(localPlatform, remotePlatform) {
		return fmt.Errorf("platform mismatch: local=%q remote=%q; cannot bootstrap", localPlatform, remotePlatform)
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	exeFile, err := os.Open(exe)
	if err != nil {
		return fmt.Errorf("open executable: %w", err)
	}
	defer exeFile.Close()

	bin := RemoteBin()
	install := r.sshCommand(installScript(bin))
	install.Stdin = exeFile
	install.Stderr = os.Stderr
	if err := install.Run(); err != nil {
		return fmt.Errorf("install binary: %w", err)
	}
	fmt.Fprintf(os.Stderr, "caravan: bootstrapped remote binary on %s\n", r.Host)
	return nil
}

func localUnameSM() string {
	goos := runtime.GOOS
	arch := runtime.GOARCH
	// Map Go GOOS/GOARCH → uname -sm output (e.g. "Darwin arm64").
	osMap := map[string]string{
		"darwin":  "Darwin",
		"linux":   "Linux",
		"freebsd": "FreeBSD",
	}
	archMap := map[string]string{
		"amd64": "x86_64",
		"arm64": "arm64",
		"386":   "i386",
	}
	uname := goos
	if v, ok := osMap[goos]; ok {
		uname = v
	}
	a := arch
	if v, ok := archMap[arch]; ok {
		a = v
	}
	return uname + " " + a
}

// shellRemotePath converts a remote path so it is safe inside a double-quoted
// shell argument while still allowing $HOME expansion.
// "~/foo" → "$HOME/foo"; "/abs" → "/abs" (unquoted later by caller wrapping in "…").
func shellRemotePath(p string) string {
	if p == "~" {
		return `"$HOME"`
	}
	if strings.HasPrefix(p, "~/") {
		return `"$HOME/` + p[2:] + `"`
	}
	return `"` + p + `"`
}

// absoluteRemotePath replaces the ~ prefix with $HOME for shell-expanded contexts.
func absoluteRemotePath(root, rel string) string {
	base := root
	if rel != "" && rel != "." {
		base = root + "/" + rel
	}
	return base
}

// --- Mkdir ---

// MkdirAll creates a directory (and parents) under the remote root.
// rel="" creates the root itself.
func (r *RemoteConn) MkdirAll(rel string) error {
	switch r.Kind {
	case transportLocal:
		target := r.Root
		if rel != "" {
			target = filepath.Join(r.Root, filepath.FromSlash(rel))
		}
		return os.MkdirAll(target, 0o755)
	case transportSSH:
		return r.mkdirSSH(rel)
	}
	return nil
}

func (r *RemoteConn) mkdirSSH(rel string) error {
	target := absoluteRemotePath(r.Root, rel)
	cmd := fmt.Sprintf("mkdir -p %s", shellRemotePath(target))
	return r.sshCommand(cmd).Run()
}

// --- Push (local → remote) ---

// Push copies files from localRoot to the remote root using tar (SSH) or
// direct file copies (local:).  paths is relative to both roots.
func (r *RemoteConn) Push(localRoot string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	switch r.Kind {
	case transportLocal:
		return r.pushLocal(localRoot, paths)
	case transportSSH:
		return r.pushSSH(localRoot, paths)
	}
	return nil
}

func (r *RemoteConn) pushLocal(localRoot string, paths []string) error {
	for _, p := range paths {
		src := filepath.Join(localRoot, filepath.FromSlash(p))
		dst := filepath.Join(r.Root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := copyFile(src, dst); err != nil {
			return fmt.Errorf("push %s: %w", p, err)
		}
	}
	return nil
}

// stagedExtractScript returns a POSIX shell script that atomically extracts a
// tar stream (read from stdin) into rootExpr by staging into a temp dir first.
// rootExpr must already be a properly quoted shell expression (e.g. the output
// of shellRemotePath).  Steps are joined with && so any failure aborts before
// the move phase, preventing partial writes from landing in the live tree.
//
// Algorithm:
//  1. Wipe any leftover staging dir from a previous interrupted run.
//  2. Create the staging dir.
//  3. Extract the tar stream into staging.
//  4. Move each file from staging into the real root (creating parent dirs as needed).
//  5. Remove the now-empty staging dir.
//
// Empty directories produced by tar (unusual in this engine — dirs are mkdir'd
// separately) are ignored; only regular files are moved.
func stagedExtractScript(rootExpr string) string {
	// rootExpr is already shell-quoted (e.g. "$HOME/foo" or "/abs/path").
	// We need a raw string for path concatenation inside the script.  We build
	// the script using a here-doc style so quoting is explicit and testable.
	return `root=` + rootExpr + ` && ` +
		`rm -rf "${root}/.caravan-staging" && ` +
		`mkdir -p "${root}/.caravan-staging" && ` +
		`tar -C "${root}/.caravan-staging" -xpf - && ` +
		// Fast path: caravan moves the files itself (one process). The shell
		// loop is the fallback for a remote binary too old to know
		// move-staging; it costs two processes per file (~4 s per 500 files).
		`{ ` + RemoteBin() + ` move-staging "${root}" 2>/dev/null || { ` +
		`cd "${root}/.caravan-staging" && ` +
		`find . -type f -print0 | while IFS= read -r -d '' f; do mkdir -p "${root}/$(dirname "$f")"; mv -f "$f" "${root}/$f"; done; }; } && ` +
		`cd / && rm -rf "${root}/.caravan-staging"`
}

func (r *RemoteConn) pushSSH(localRoot string, paths []string) error {
	// Write the file list to a temp file.
	tmpList, err := os.CreateTemp("", "caravan-push-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmpList.Name())
	for _, p := range paths {
		if _, err := fmt.Fprintln(tmpList, p); err != nil {
			tmpList.Close()
			return err
		}
	}
	if err := tmpList.Close(); err != nil {
		return err
	}

	remoteRoot := shellRemotePath(r.Root)
	sshScript := fmt.Sprintf(`mkdir -p %s && %s`, remoteRoot, stagedExtractScript(remoteRoot))

	tarCmd := exec.Command("tar", "-C", localRoot, "-cf", "-", "-T", tmpList.Name())
	sshCmd := r.sshCommand(sshScript)

	pr, pw := io.Pipe()
	tarCmd.Stdout = pw
	tarCmd.Stderr = os.Stderr
	sshCmd.Stdin = pr
	sshCmd.Stderr = os.Stderr

	if err := sshCmd.Start(); err != nil {
		pw.Close()
		return fmt.Errorf("ssh push: start ssh: %w", err)
	}
	if err := tarCmd.Start(); err != nil {
		pw.CloseWithError(err)
		sshCmd.Wait() //nolint
		return fmt.Errorf("ssh push: start tar: %w", err)
	}

	var tarErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer pw.Close()
		tarErr = tarCmd.Wait()
	}()

	sshErr := sshCmd.Wait()
	wg.Wait()

	if tarErr != nil {
		return fmt.Errorf("ssh push tar: %w", tarErr)
	}
	if sshErr != nil {
		return fmt.Errorf("ssh push: %w", sshErr)
	}
	return nil
}

// --- Pull (remote → local) ---

// Pull fetches files from the remote root to localRoot.
func (r *RemoteConn) Pull(localRoot string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	switch r.Kind {
	case transportLocal:
		return r.pullLocal(localRoot, paths)
	case transportSSH:
		return r.pullSSH(localRoot, paths)
	}
	return nil
}

func (r *RemoteConn) pullLocal(localRoot string, paths []string) error {
	for _, p := range paths {
		src := filepath.Join(r.Root, filepath.FromSlash(p))
		dst := filepath.Join(localRoot, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := copyFile(src, dst); err != nil {
			return fmt.Errorf("pull %s: %w", p, err)
		}
	}
	return nil
}

func (r *RemoteConn) pullSSH(localRoot string, paths []string) error {
	listData := strings.Join(paths, "\n") + "\n"
	remoteRoot := shellRemotePath(r.Root)
	sshScript := fmt.Sprintf(
		`cd %s && cat > /tmp/caravan-list-%d && tar -cf - -T /tmp/caravan-list-%d && rm -f /tmp/caravan-list-%d`,
		remoteRoot, os.Getpid(), os.Getpid(), os.Getpid(),
	)

	stagingDir := filepath.Join(localRoot, ".caravan-staging")

	// Remove any leftover staging dir from a previous interrupted run.
	if err := os.RemoveAll(stagingDir); err != nil {
		return fmt.Errorf("ssh pull: remove old staging: %w", err)
	}
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return fmt.Errorf("ssh pull: mkdir staging: %w", err)
	}

	sshCmd := r.sshCommand(sshScript)
	sshCmd.Stdin = strings.NewReader(listData)
	sshCmd.Stderr = os.Stderr

	// Extract into the staging dir — not the live tree.
	tarCmd := exec.Command("tar", "-C", stagingDir, "-xpf", "-")
	tarCmd.Stderr = os.Stderr

	pr, pw := io.Pipe()
	sshCmd.Stdout = pw
	tarCmd.Stdin = pr

	if err := tarCmd.Start(); err != nil {
		os.RemoveAll(stagingDir) //nolint
		return fmt.Errorf("ssh pull: start tar: %w", err)
	}

	var sshErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer pw.Close()
		sshErr = sshCmd.Run()
	}()

	tarErr := tarCmd.Wait()
	wg.Wait()

	if tarErr != nil {
		os.RemoveAll(stagingDir) //nolint
		return fmt.Errorf("ssh pull tar: %w", tarErr)
	}
	if sshErr != nil {
		os.RemoveAll(stagingDir) //nolint
		return fmt.Errorf("ssh pull: %w", sshErr)
	}

	// Tar succeeded: move each file atomically into the live tree.
	moveErr := moveStaged(stagingDir, localRoot)

	os.RemoveAll(stagingDir) //nolint
	if moveErr != nil {
		return fmt.Errorf("ssh pull: stage move: %w", moveErr)
	}
	return nil
}

// --- Delete ---

// DeleteFiles removes files (not dirs) under the remote root.
func (r *RemoteConn) DeleteFiles(paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	switch r.Kind {
	case transportLocal:
		for _, p := range paths {
			if err := os.Remove(filepath.Join(r.Root, filepath.FromSlash(p))); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	case transportSSH:
		return r.deleteSSH(paths, false)
	}
	return nil
}

// DeleteDir removes a directory (recursively) under the remote root.
func (r *RemoteConn) DeleteDir(path string) error {
	switch r.Kind {
	case transportLocal:
		return os.RemoveAll(filepath.Join(r.Root, filepath.FromSlash(path)))
	case transportSSH:
		return r.deleteSSH([]string{path}, true)
	}
	return nil
}

func (r *RemoteConn) deleteSSH(paths []string, recursive bool) error {
	var args []string
	if recursive {
		args = append(args, "-rf")
	}
	// Paths must not contain single quotes (guaranteed by ScanDir skip).
	for _, p := range paths {
		abs := absoluteRemotePath(r.Root, p)
		if strings.HasPrefix(abs, "~/") {
			abs = `"$HOME/` + abs[2:] + `"`
		} else if abs == "~" {
			abs = `"$HOME"`
		} else {
			abs = `'` + abs + `'`
		}
		args = append(args, abs)
	}
	cmd := "rm " + strings.Join(args, " ")
	return r.sshCommand(cmd).Run()
}

// --- Rsync delta transfer ---

// rsyncArgs constructs the rsync command-line arguments for a single-file
// delta transfer between the local machine and a remote host over SSH.
//
// When push is true:  rsync … <localPath> <host>:'<remotePath>'
// When push is false: rsync … <host>:'<remotePath>' <localPath>
//
// Flags used: -pt (preserve permissions and mtimes); these are supported by
// openrsync (macOS) as well as GNU rsync.  -e overrides the remote shell to
// ssh with BatchMode=yes so the transfer never prompts for a passphrase.
// Remote paths that start with ~/ are converted to "$HOME/…" so the shell
// expands them correctly inside the single-quoted argument wrapper we use;
// for paths that start with ~/ we switch to double-quotes to allow $HOME.
func (r *RemoteConn) rsyncArgs(push bool, localPath, remotePath string) []string {
	remote := formatRsyncRemotePath(r.Host, remotePath)
	args := []string{"-pt", "-e", r.sshCarrier()}
	if push {
		args = append(args, localPath, remote)
	} else {
		args = append(args, remote, localPath)
	}
	return args
}

// formatRsyncRemotePath formats host:path for rsync, handling ~/ expansion.
func formatRsyncRemotePath(host, remotePath string) string {
	if remotePath == "~" {
		return host + `:` + `"$HOME"`
	}
	if strings.HasPrefix(remotePath, "~/") {
		// Use double-quotes so $HOME is expanded by the receiving shell.
		return host + `:"$HOME/` + remotePath[2:] + `"`
	}
	return host + `:'` + remotePath + `'`
}

// PushDelta transfers files from localRoot to the remote root using rsync
// delta transfer for each file individually. Only supported for SSH transport;
// for local: transport it falls back to copyFile.
//
// On per-file rsync failure the error is returned so the caller can fall back
// to the tar batch path.
func (r *RemoteConn) PushDelta(localRoot string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	switch r.Kind {
	case transportLocal:
		// No benefit from rsync on local:; use direct copy.
		return r.pushLocal(localRoot, paths)
	case transportSSH:
		for _, p := range paths {
			localPath := filepath.Join(localRoot, filepath.FromSlash(p))
			remotePath := absoluteRemotePath(r.Root, p)

			// Ensure the parent directory exists on the remote.
			parentRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(p)))
			if parentRel == "." {
				parentRel = ""
			}
			if err := r.mkdirSSH(parentRel); err != nil {
				return fmt.Errorf("rsync push mkdir remote parent %s: %w", parentRel, err)
			}

			args := r.rsyncArgs(true, localPath, remotePath)
			cmd := exec.Command("rsync", args...)
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("rsync push %s: %w", p, err)
			}
		}
		return nil
	}
	return nil
}

// PullDelta fetches files from the remote root to localRoot using rsync delta
// transfer for each file individually. Only supported for SSH transport;
// for local: transport it falls back to copyFile.
func (r *RemoteConn) PullDelta(localRoot string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	switch r.Kind {
	case transportLocal:
		// No benefit from rsync on local:; use direct copy.
		return r.pullLocal(localRoot, paths)
	case transportSSH:
		for _, p := range paths {
			localPath := filepath.Join(localRoot, filepath.FromSlash(p))
			remotePath := absoluteRemotePath(r.Root, p)

			// Ensure the parent directory exists locally.
			if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
				return fmt.Errorf("rsync pull mkdir local parent %s: %w", filepath.Dir(localPath), err)
			}

			args := r.rsyncArgs(false, localPath, remotePath)
			cmd := exec.Command("rsync", args...)
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("rsync pull %s: %w", p, err)
			}
		}
		return nil
	}
	return nil
}

// --- Chmod ---

// ChmodPair describes one (path, permission-bits) entry for a Chmod batch.
type ChmodPair struct {
	Path string
	Mode uint32 // permission bits only (e.g. 0o755)
}

// Chmod applies permission changes to a batch of paths under the remote root.
// For SSH transport a single shell invocation is used (one chmod call per
// unique mode value, or multiple args when modes match; for simplicity we
// issue one chmod per pair joined into a single ssh session with &&).
// For local: transport os.Chmod is called directly.
func (r *RemoteConn) Chmod(pairs []ChmodPair) error {
	if len(pairs) == 0 {
		return nil
	}
	switch r.Kind {
	case transportLocal:
		for _, cp := range pairs {
			target := filepath.Join(r.Root, filepath.FromSlash(cp.Path))
			if err := os.Chmod(target, fs.FileMode(cp.Mode)); err != nil {
				return fmt.Errorf("chmod %s: %w", cp.Path, err)
			}
		}
		return nil
	case transportSSH:
		return r.chmodSSH(pairs)
	}
	return nil
}

func (r *RemoteConn) chmodSSH(pairs []ChmodPair) error {
	// Build a single shell command: chmod <octal> <path> && chmod <octal> <path> …
	// Reuse the same quoting helpers used by deleteSSH.
	quoteAbs := func(abs string) string {
		if strings.HasPrefix(abs, "~/") {
			return `"$HOME/` + abs[2:] + `"`
		} else if abs == "~" {
			return `"$HOME"`
		}
		return `'` + abs + `'`
	}

	var parts []string
	for _, cp := range pairs {
		abs := absoluteRemotePath(r.Root, cp.Path)
		parts = append(parts, fmt.Sprintf("chmod %04o %s", cp.Mode, quoteAbs(abs)))
	}
	cmd := strings.Join(parts, " && ")
	return r.sshCommand(cmd).Run()
}

// --- Helpers ---

// copyFile copies src to dst atomically, preserving mode and mtime.
//
// The content is written to dst+".caravan-tmp" first; the file is then
// chmod'd to the source's permission bits and renamed over dst.  Because
// rename(2) is atomic on the same filesystem, an interrupted copy never
// leaves a truncated file in place at dst.  The temp file is removed on
// any error path.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	info, err := in.Stat()
	if err != nil {
		return err
	}

	tmp := dst + ".caravan-tmp"

	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode())
	if err != nil {
		return err
	}

	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp) //nolint
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp) //nolint
		return err
	}

	// Set permissions on the temp file before rename so the destination
	// atomically appears with the correct mode.
	if err := os.Chmod(tmp, info.Mode()); err != nil {
		os.Remove(tmp) //nolint
		return err
	}

	// Atomic rename: dst is never in a partial state.
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp) //nolint
		return err
	}

	// Preserve mtime (best-effort; runs after rename so dst is already visible).
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

// defaultRemoteBin is where caravan installs itself on a remote.
const defaultRemoteBin = "~/.local/bin/caravan"

// RemoteBin is the caravan path used on remotes. CARAVAN_REMOTE_BIN overrides it
// so a test build can run beside the installed one without replacing it. The
// value is spliced into a remote shell command unquoted (so ~ expands), so it
// is accepted only if it uses safe path characters; otherwise the default wins.
func RemoteBin() string {
	v := os.Getenv("CARAVAN_REMOTE_BIN")
	if v == "" || !safeRemoteBin(v) {
		return defaultRemoteBin
	}
	return v
}

func safeRemoteBin(v string) bool {
	if strings.HasSuffix(v, "/") {
		return false
	}
	for _, c := range v {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '/' || c == '.' || c == '_' || c == '-' || c == '~':
		default:
			return false
		}
	}
	return true
}

// moveStaged renames every regular file under stagingDir to the same relative
// path under root, creating directories as needed. Each rename is atomic, so a
// reader sees either the old file or the complete new one.
func moveStaged(stagingDir, root string) error {
	return filepath.WalkDir(stagingDir, func(srcPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(stagingDir, srcPath)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(root, rel), 0o755)
		}
		dst := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.Rename(srcPath, dst)
	})
}

// CmdMoveStaging implements `caravan move-staging ROOT`, run on the remote by
// a push: it moves ROOT/.caravan-staging into ROOT in one process.
func CmdMoveStaging(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: caravan move-staging ROOT")
		return 2
	}
	root := args[0]
	if err := moveStaged(filepath.Join(root, ".caravan-staging"), root); err != nil {
		fmt.Fprintf(os.Stderr, "move-staging: %v\n", err)
		return 1
	}
	return 0
}

// Stat returns the remote entries for paths (relative to the root). It fails
// if the remote binary is a different version, so callers fall back to a full
// scan rather than trust an older binary that may not know `stat`.
func (r *RemoteConn) Stat(paths []string, hashFiles bool) (map[string]Entry, error) {
	if r.Kind == transportLocal {
		return StatPaths(r.Root, paths, hashFiles), nil
	}
	flags := " --json"
	if hashFiles {
		flags += " --hash"
	}
	cmd := r.sshCommand(fmt.Sprintf(`%s stat%s %s`, RemoteBin(), flags, shellRemotePath(r.Root)))
	cmd.Stdin = strings.NewReader(strings.Join(paths, "\n") + "\n")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("remote stat: %w (stderr: %s)", err, errb.String())
	}
	var res ScanResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		return nil, fmt.Errorf("parse remote stat: %w", err)
	}
	if versionOlder(res.Version, buildinfo.Version) {
		return nil, fmt.Errorf("remote stat: remote version %q is older than %q", res.Version, buildinfo.Version)
	}
	return res.Entries, nil
}

// remoteVersions remembers the version each remote reported on its last full
// scan, keyed by host and root. RemoteConn values are rebuilt every watch
// iteration, so the cache lives at package level.
var remoteVersions sync.Map

func remoteKey(r *RemoteConn) string { return r.Host + "\x00" + r.Root }

func rememberRemoteVersion(r *RemoteConn, v string) { remoteVersions.Store(remoteKey(r), v) }

// remoteAtLeastLocal reports whether the remote last reported a version at
// least as new as this binary, so it understands every flag this one sends.
func remoteAtLeastLocal(r *RemoteConn) bool {
	v, ok := remoteVersions.Load(remoteKey(r))
	return ok && !versionOlder(v.(string), buildinfo.Version)
}

// versionOlder reports whether a is an older release than b. Versions are
// dotted numbers ("0.8.1"); an empty or unparseable version counts as oldest.
func versionOlder(a, b string) bool {
	pa, oka := parseVersion(a)
	pb, okb := parseVersion(b)
	if !okb {
		return false
	}
	if !oka {
		return true
	}
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

func parseVersion(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// installScript writes the binary to a temp file beside the target and
// renames it into place. Overwriting a running or previously executed Mach-O
// in place makes macOS kill every later launch of it (SIGKILL, exit 137),
// because the kernel caches the old code signature against the inode; a
// rename gives the new binary a fresh inode. It also means a reader never
// sees a half-written binary.
func installScript(bin string) string {
	return fmt.Sprintf(`mkdir -p %s && cat > %s.new.$$ && chmod +x %s.new.$$ && mv -f %s.new.$$ %s`,
		path.Dir(bin), bin, bin, bin, bin)
}
