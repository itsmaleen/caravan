package wip

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"caravan/internal/syncengine"
)

// The WIP daemon is a periodic job, not a long-running one: launchd's
// StartInterval on macOS, a systemd --user timer on Linux. Each tick runs
// `caravan wip snapshot` once and exits, so a sleeping laptop simply catches
// up on wake instead of holding a process open.

const (
	launchdLabel = "dev.caravan.wip"
	systemdName  = "caravan-wip"
)

// DaemonBackend forces "launchd" or "systemd"; empty picks from runtime.GOOS.
var DaemonBackend = ""

// launchctlRun / systemctlRun are replaced in tests.
var launchctlRun = func(args ...string) ([]byte, error) {
	return exec.Command("launchctl", args...).CombinedOutput()
}

var systemctlRun = func(args ...string) ([]byte, error) {
	return exec.Command("systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
}

// UnitFileName is the file doctor looks for to tell whether the daemon is
// installed: the plist on macOS, the timer on Linux.
func UnitFileName(goos string) string {
	if goos == "linux" {
		return systemdName + ".timer"
	}
	return launchdLabel + ".plist"
}

func backend() (string, error) {
	if DaemonBackend != "" {
		return DaemonBackend, nil
	}
	switch runtime.GOOS {
	case "darwin":
		return "launchd", nil
	case "linux":
		return "systemd", nil
	}
	return "", fmt.Errorf("no service manager for %s (supported: macOS/launchd, Linux/systemd)", runtime.GOOS)
}

// daemonFiles returns the definition files and their contents.
type daemonFile struct {
	path, body string
}

func daemonLogPath(be string) string {
	if be == "launchd" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "."
		}
		return filepath.Join(home, "Library", "Logs", "caravan", "wip.log")
	}
	return filepath.Join(syncengine.SystemdLogDirPath(), "wip.log")
}

func renderDaemon(be, binPath, manifestPath string, interval time.Duration, logPath string) []daemonFile {
	secs := int(interval.Round(time.Second) / time.Second)
	if secs < 60 {
		secs = 60
	}
	args := []string{binPath, "wip", "snapshot", "-f", manifestPath}
	if be == "launchd" {
		var a strings.Builder
		for _, s := range args {
			a.WriteString("\t\t<string>" + syncengine.XMLEscape(s) + "</string>\n")
		}
		// launchd starts jobs with PATH=/usr/bin:/bin:/usr/sbin:/sbin; keep
		// the installing shell's PATH so a Homebrew git is the one used.
		pathEnv := os.Getenv("PATH")
		if pathEnv == "" {
			pathEnv = "/usr/bin:/bin:/usr/sbin:/sbin"
		}
		plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
  "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + launchdLabel + `</string>
	<key>ProgramArguments</key>
	<array>
` + a.String() + `	</array>
	<key>StartInterval</key>
	<integer>` + fmt.Sprint(secs) + `</integer>
	<key>RunAtLoad</key>
	<true/>
	<key>ProcessType</key>
	<string>Background</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>` + syncengine.XMLEscape(pathEnv) + `</string>
	</dict>
	<key>StandardOutPath</key>
	<string>` + syncengine.XMLEscape(logPath) + `</string>
	<key>StandardErrorPath</key>
	<string>` + syncengine.XMLEscape(logPath) + `</string>
</dict>
</plist>
`
		return []daemonFile{{filepath.Join(syncengine.LaunchAgentsDirPath(), launchdLabel+".plist"), plist}}
	}

	quoted := make([]string, len(args))
	for i, s := range args {
		quoted[i] = syncengine.SystemdQuote(s)
	}
	dir := syncengine.SystemdUnitDirPath()
	service := `[Unit]
Description=caravan wip snapshot (push uncommitted work to the wip remote)
Documentation=https://github.com/itsmaleen/caravan
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=` + strings.Join(quoted, " ") + `
StandardOutput=append:` + syncengine.SystemdEscape(logPath) + `
StandardError=append:` + syncengine.SystemdEscape(logPath) + `
`
	timer := `[Unit]
Description=caravan wip snapshot every ` + interval.String() + `

[Timer]
OnActiveSec=1min
OnUnitActiveSec=` + fmt.Sprint(secs) + `s
Unit=` + systemdName + `.service

[Install]
WantedBy=timers.target
`
	return []daemonFile{
		{filepath.Join(dir, systemdName+".service"), service},
		{filepath.Join(dir, systemdName+".timer"), timer},
	}
}

func daemonStart(be string, files []daemonFile) error {
	if be == "launchd" {
		out, err := launchctlRun("bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), files[0].path)
		if err == nil || strings.Contains(string(out), "already") {
			return nil
		}
		if _, err := launchctlRun("load", files[0].path); err != nil {
			return fmt.Errorf("launchctl load: %w", err)
		}
		return nil
	}
	if out, err := systemctlRun("daemon-reload"); err != nil {
		return fmt.Errorf("systemctl --user daemon-reload: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := systemctlRun("enable", "--now", systemdName+".timer"); err != nil {
		return fmt.Errorf("systemctl --user enable --now %s.timer: %w: %s", systemdName, err, strings.TrimSpace(string(out)))
	}
	syncengine.WarnIfNoLinger()
	return nil
}

// daemonStop is best effort: "not loaded" is the normal case on a first install.
func daemonStop(be string) {
	if be == "launchd" {
		_, _ = launchctlRun("bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), launchdLabel))
		return
	}
	_, _ = systemctlRun("disable", "--now", systemdName+".timer")
	_, _ = systemctlRun("stop", systemdName+".service")
}

func daemonLoaded(be string) bool {
	if be == "launchd" {
		_, err := launchctlRun("print", fmt.Sprintf("gui/%d/%s", os.Getuid(), launchdLabel))
		return err == nil
	}
	out, err := systemctlRun("show", systemdName+".timer", "-p", "ActiveState")
	return err == nil && strings.Contains(string(out), "ActiveState=active")
}

// DaemonInstall writes the job definition and starts it.
func DaemonInstall(binPath, manifestPath string, interval time.Duration) error {
	be, err := backend()
	if err != nil {
		return err
	}
	logPath := daemonLogPath(be)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return err
	}
	files := renderDaemon(be, binPath, manifestPath, interval, logPath)
	daemonStop(be)
	for _, f := range files {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
			return err
		}
		if err := syncengine.WriteFileAtomic(f.path, []byte(f.body), 0o644); err != nil {
			return err
		}
	}
	if err := daemonStart(be, files); err != nil {
		return err
	}
	for _, f := range files {
		fmt.Printf("wip daemon: installed %s\n", f.path)
	}
	fmt.Printf("wip daemon: snapshot every %s, log %s\n", interval, logPath)
	return nil
}

// DaemonUninstall stops the job and removes its files.
func DaemonUninstall() error {
	be, err := backend()
	if err != nil {
		return err
	}
	daemonStop(be)
	for _, f := range renderDaemon(be, "", "", time.Minute, "") {
		if err := os.Remove(f.path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if be == "systemd" {
		_, _ = systemctlRun("daemon-reload")
	}
	fmt.Println("wip daemon: uninstalled")
	return nil
}

// DaemonStatus prints whether the job is installed and loaded, and the last
// successful snapshot.
func DaemonStatus() error {
	be, err := backend()
	if err != nil {
		return err
	}
	files := renderDaemon(be, "", "", time.Minute, "")
	installed := true
	for _, f := range files {
		if _, err := os.Stat(f.path); err != nil {
			installed = false
		}
	}
	glyph := func(b bool) string {
		if b {
			return "✓"
		}
		return "✗"
	}
	fmt.Printf("%s installed  %s\n", glyph(installed), files[len(files)-1].path)
	fmt.Printf("%s loaded     %s\n", glyph(daemonLoaded(be)), be)
	last := "never"
	if st, err := LoadState(); err == nil && st.LastSuccess != 0 {
		t := time.Unix(0, st.LastSuccess)
		last = fmt.Sprintf("%s (%s ago)", t.Local().Format(time.RFC3339), time.Since(t).Round(time.Second))
	}
	fmt.Printf("  last good  %s\n", last)
	fmt.Printf("  log        %s\n", daemonLogPath(be))
	return nil
}
