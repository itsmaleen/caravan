// Package wip implements `caravan wip`: periodic snapshots of uncommitted
// work, local branches and unpushed commits in every git repo and worktree
// under [wip].roots, pushed to private bare repos on an always-on host so
// another machine can pick the work up. Snapshots never touch HEAD, the
// index, the working tree or the stash, and push only to the wip remote.
package wip

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"caravan/internal/cliargs"
	"caravan/internal/manifest"
)

const usage = `Usage:
  caravan wip snapshot [--dry-run] [-f MANIFEST]   snapshot every repo under [wip].roots and push it
  caravan wip list [--json] [-f MANIFEST]          show the remote index (what each machine pushed)
  caravan wip fetch <bare-name|path> [--machine M] [--dest DIR] [--force] [-f MANIFEST]
                                                   check the newest matching snapshot out locally
  caravan wip daemon <install|uninstall|status> [-f MANIFEST]
                                                   run snapshot every [wip].interval (launchd / systemd timer)`

// CmdWip dispatches `caravan wip <sub>`.
func CmdWip(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "snapshot":
		return cmdSnapshot(args[1:])
	case "list", "ls":
		return cmdList(args[1:])
	case "fetch":
		return cmdFetch(args[1:])
	case "daemon":
		return cmdDaemon(args[1:])
	case "help", "-h", "--help":
		fmt.Println(usage)
		return 0
	}
	fmt.Fprintf(os.Stderr, "wip: unknown sub-command %q\n\n%s\n", args[0], usage)
	return 2
}

func loadWip(flagPath, cmd string) (*manifest.Manifest, string, bool) {
	mpath := manifest.ResolvePath(flagPath)
	m, err := manifest.Load(mpath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "wip %s: %v\n", cmd, err)
		return nil, "", false
	}
	if m.Wip == nil {
		fmt.Fprintf(os.Stderr, "wip %s: no [wip] block in %s\n", cmd, mpath)
		return nil, "", false
	}
	return m, mpath, true
}

func cmdSnapshot(args []string) int {
	fs := flag.NewFlagSet("wip snapshot", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	f := fs.String("f", "", "manifest path")
	dry := fs.Bool("dry-run", false, "build snapshots, push nothing")
	if _, err := cliargs.ParseAnywhere(fs, args); err != nil {
		return 2
	}
	m, _, ok := loadWip(*f, "snapshot")
	if !ok {
		return 1
	}
	sum, err := Snapshot(Options{
		Remote:       m.Wip.Remote,
		Roots:        m.Wip.Roots,
		MaxFileBytes: m.Wip.MaxFileBytes(),
		Excludes:     m.Wip.Exclude,
		DryRun:       *dry,
	})
	if errors.Is(err, errBusy) {
		fmt.Println("wip: another snapshot is running; skipping")
		return 0
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "wip snapshot: %v\n", err)
		return 1
	}
	if sum.AllFailed() {
		return 1
	}
	return 0
}

func cmdList(args []string) int {
	fs := flag.NewFlagSet("wip list", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	f := fs.String("f", "", "manifest path")
	asJSON := fs.Bool("json", false, "print index.json")
	if _, err := cliargs.ParseAnywhere(fs, args); err != nil {
		return 2
	}
	m, _, ok := loadWip(*f, "list")
	if !ok {
		return 1
	}
	if err := List(m.Wip.Remote, *asJSON, os.Stdout, time.Now()); err != nil {
		fmt.Fprintf(os.Stderr, "wip list: %v\n", err)
		return 1
	}
	return 0
}

func cmdFetch(args []string) int {
	fs := flag.NewFlagSet("wip fetch", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	f := fs.String("f", "", "manifest path")
	machine := fs.String("machine", "", "only snapshots from this machine")
	dest := fs.String("dest", "", "checkout directory")
	force := fs.Bool("force", false, "overwrite local changes in an existing checkout")
	pos, err := cliargs.ParseAnywhere(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	m, _, ok := loadWip(*f, "fetch")
	if !ok {
		return 1
	}
	path, err := Fetch(FetchOptions{Remote: m.Wip.Remote, Target: pos[0], Machine: *machine, Dest: *dest, Force: *force})
	if err != nil {
		fmt.Fprintf(os.Stderr, "wip fetch: %v\n", err)
		return 1
	}
	fmt.Println(path)
	return 0
}

func cmdDaemon(args []string) int {
	fs := flag.NewFlagSet("wip daemon", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	f := fs.String("f", "", "manifest path")
	pos, err := cliargs.ParseAnywhere(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	switch pos[0] {
	case "install":
		m, mpath, ok := loadWip(*f, "daemon install")
		if !ok {
			return 1
		}
		bin, err := os.Executable()
		if err != nil {
			fmt.Fprintf(os.Stderr, "wip daemon install: %v\n", err)
			return 1
		}
		if abs, err := filepath.Abs(mpath); err == nil {
			mpath = abs
		}
		err = DaemonInstall(bin, mpath, m.Wip.IntervalDuration())
		if err != nil {
			fmt.Fprintf(os.Stderr, "wip daemon install: %v\n", err)
			return 1
		}
	case "uninstall":
		err = DaemonUninstall()
	case "status":
		err = DaemonStatus()
	default:
		fmt.Fprintf(os.Stderr, "wip daemon: unknown sub-command %q\n\n%s\n", pos[0], usage)
		return 2
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "wip daemon %s: %v\n", pos[0], err)
		return 1
	}
	return 0
}
