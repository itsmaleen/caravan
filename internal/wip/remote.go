package wip

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// remote is where the bare repos and index.json live: a directory on an ssh
// host, or a local directory (mounted volume, tests).
type remote struct {
	local bool
	host  string // ssh only
	dir   string // as written; ssh dirs may start with ~
}

func parseRemote(spec string) (*remote, error) {
	if p := strings.TrimPrefix(spec, "local:"); filepath.IsAbs(p) {
		return &remote{local: true, dir: filepath.Clean(p)}, nil
	}
	i := strings.LastIndex(spec, ":")
	if i <= 0 || i == len(spec)-1 {
		return nil, fmt.Errorf("wip remote %q: want user@host:dir or an absolute local path", spec)
	}
	r := &remote{host: spec[:i], dir: strings.TrimSuffix(spec[i+1:], "/")}
	if strings.ContainsAny(r.dir, "\"`$\\\n'") {
		return nil, fmt.Errorf("wip remote %q: directory may not contain quotes, $, ` or \\", spec)
	}
	if strings.HasPrefix(r.host, "-") {
		return nil, fmt.Errorf("wip remote %q: host may not start with -", spec)
	}
	return r, nil
}

func (r *remote) String() string {
	if r.local {
		return r.dir
	}
	return r.host + ":" + r.dir
}

// shellDir is the remote dir as a double-quoted sh word with ~ → $HOME.
func (r *remote) shellDir() string {
	switch {
	case r.dir == "~":
		return `"$HOME"`
	case strings.HasPrefix(r.dir, "~/"):
		return `"$HOME/` + r.dir[2:] + `"`
	}
	return `"` + r.dir + `"`
}

// repoURL is the git URL of one bare repo. scp-style paths are already
// relative to the remote home, so a leading ~/ is dropped rather than
// trusting every git server to expand it.
func (r *remote) repoURL(bare string) string {
	if r.local {
		return filepath.Join(r.dir, bare)
	}
	d := r.dir
	switch {
	case d == "~":
		d = "."
	case strings.HasPrefix(d, "~/"):
		d = d[2:]
	}
	return r.host + ":" + d + "/" + bare
}

func (r *remote) ssh(stdin []byte, script string) ([]byte, error) {
	args := append(append([]string{}, sshOpts...), r.host, script)
	cmd := exec.Command("ssh", args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("ssh %s: %s", r.host, msg)
	}
	return stdout.Bytes(), nil
}

// ensureBare creates the bare repo if it does not exist yet. Names are
// sanitized by bareName, so they are safe inside single quotes.
func (r *remote) ensureBare(name string) error {
	if r.local {
		p := filepath.Join(r.dir, name)
		if _, err := os.Stat(filepath.Join(p, "HEAD")); err == nil {
			return nil
		}
		if err := os.MkdirAll(r.dir, 0o700); err != nil {
			return err
		}
		_, err := git(r.dir, nil, nil, "init", "--bare", "-q", p)
		return err
	}
	script := fmt.Sprintf("set -e; umask 077; mkdir -p %s; cd %s; test -f '%s/HEAD' || git init --bare -q '%s'",
		r.shellDir(), r.shellDir(), name, name)
	_, err := r.ssh(nil, script)
	return err
}

// readIndex returns index.json's bytes, or nil when there is none yet.
func (r *remote) readIndex() ([]byte, error) {
	if r.local {
		b, err := os.ReadFile(filepath.Join(r.dir, indexFile))
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return b, err
	}
	out, err := r.ssh(nil, fmt.Sprintf("f=%s/%s; if [ -f \"$f\" ]; then cat \"$f\"; fi", r.shellDir(), indexFile))
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}
	return out, nil
}

// writeIndex replaces index.json atomically (temp file + rename).
func (r *remote) writeIndex(data []byte) error {
	if r.local {
		if err := os.MkdirAll(r.dir, 0o700); err != nil {
			return err
		}
		tmp, err := os.CreateTemp(r.dir, ".index.json.tmp*")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		if _, err := tmp.Write(data); err != nil {
			tmp.Close()
			return err
		}
		if err := tmp.Close(); err != nil {
			return err
		}
		return os.Rename(tmp.Name(), filepath.Join(r.dir, indexFile))
	}
	d := r.shellDir()
	script := fmt.Sprintf("set -e; umask 077; mkdir -p %s; t=%s/.%s.tmp.$$; cat > \"$t\"; mv -f \"$t\" %s/%s",
		d, d, indexFile, d, indexFile)
	_, err := r.ssh(data, script)
	return err
}
