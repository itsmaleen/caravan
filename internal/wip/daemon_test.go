package wip

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"caravan/internal/syncengine"
)

func stubDaemon(t *testing.T, be string) (dir string, calls *[]string) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("USER", "")
	origBE, origLA, origSD := DaemonBackend, syncengine.LaunchAgentsDir, syncengine.SystemdUnitDir
	origL, origS := launchctlRun, systemctlRun
	DaemonBackend = be
	syncengine.LaunchAgentsDir = filepath.Join(dir, "LaunchAgents")
	syncengine.SystemdUnitDir = filepath.Join(dir, "systemd")
	var log []string
	launchctlRun = func(args ...string) ([]byte, error) {
		log = append(log, "launchctl "+strings.Join(args, " "))
		return nil, nil
	}
	systemctlRun = func(args ...string) ([]byte, error) {
		log = append(log, "systemctl "+strings.Join(args, " "))
		return []byte("ActiveState=active\n"), nil
	}
	t.Cleanup(func() {
		DaemonBackend, syncengine.LaunchAgentsDir, syncengine.SystemdUnitDir = origBE, origLA, origSD
		launchctlRun, systemctlRun = origL, origS
	})
	return dir, &log
}

func TestLaunchdPlist(t *testing.T) {
	files := renderDaemon("launchd", "/bin/caravan", "/m & n.toml", 10*time.Minute, "/log/wip.log")
	if len(files) != 1 || !strings.HasSuffix(files[0].path, "dev.caravan.wip.plist") {
		t.Fatalf("files = %+v", files)
	}
	p := files[0].body
	for _, want := range []string{
		"<key>StartInterval</key>\n\t<integer>600</integer>",
		"<string>wip</string>\n\t\t<string>snapshot</string>",
		"/m &amp; n.toml",
		"<key>RunAtLoad</key>",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("plist missing %q\n%s", want, p)
		}
	}
	if strings.Contains(p, "KeepAlive") {
		t.Error("a periodic job must not be KeepAlive")
	}
}

func TestSystemdTimer(t *testing.T) {
	files := renderDaemon("systemd", "/opt/my bin/caravan", "/m.toml", 90*time.Minute, "/log/wip.log")
	if len(files) != 2 {
		t.Fatalf("want service + timer, got %d", len(files))
	}
	svc, timer := files[0].body, files[1].body
	if !strings.Contains(svc, "Type=oneshot") || !strings.Contains(svc, `ExecStart="/opt/my bin/caravan" wip snapshot -f /m.toml`) {
		t.Errorf("service:\n%s", svc)
	}
	if !strings.Contains(timer, "OnUnitActiveSec=5400s") || !strings.Contains(timer, "WantedBy=timers.target") {
		t.Errorf("timer:\n%s", timer)
	}
	if filepath.Base(files[1].path) != UnitFileName("linux") {
		t.Errorf("doctor would look for %s, install writes %s", UnitFileName("linux"), files[1].path)
	}
}

func TestDaemonInstallUninstall(t *testing.T) {
	for _, be := range []string{"launchd", "systemd"} {
		t.Run(be, func(t *testing.T) {
			_, calls := stubDaemon(t, be)
			if err := DaemonInstall("/bin/caravan", "/m.toml", 10*time.Minute); err != nil {
				t.Fatal(err)
			}
			files := renderDaemon(be, "", "", time.Minute, "")
			for _, f := range files {
				if _, err := os.Stat(f.path); err != nil {
					t.Errorf("not written: %s", f.path)
				}
			}
			joined := strings.Join(*calls, "\n")
			want := "launchctl bootstrap"
			if be == "systemd" {
				want = "systemctl enable --now caravan-wip.timer"
			}
			if !strings.Contains(joined, want) {
				t.Errorf("calls missing %q:\n%s", want, joined)
			}
			if err := DaemonUninstall(); err != nil {
				t.Fatal(err)
			}
			for _, f := range files {
				if _, err := os.Stat(f.path); err == nil {
					t.Errorf("still present after uninstall: %s", f.path)
				}
			}
		})
	}
}
