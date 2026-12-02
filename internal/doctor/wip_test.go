package doctor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"caravan/internal/manifest"
	"caravan/internal/wip"
)

func TestCheckWip(t *testing.T) {
	stateDir := t.TempDir()
	unitDir := t.TempDir()
	origState, origUnit := wip.StateDir, DaemonUnitDirOverride
	wip.StateDir, DaemonUnitDirOverride = stateDir, unitDir
	t.Cleanup(func() { wip.StateDir, DaemonUnitDirOverride = origState, origUnit })

	if got := checkWip(&manifest.Manifest{}, time.Now()); got != nil {
		t.Fatalf("no [wip] block should give no rows, got %v", got)
	}

	m := &manifest.Manifest{Wip: &manifest.Wip{Remote: "/x", Roots: []string{"/y"}, Interval: "10m"}}
	now := time.Now()
	rows := checkWip(m, now)
	if len(rows) != 2 || rows[0].status != statusWarn || rows[1].status != statusWarn {
		t.Fatalf("never snapshotted + no daemon should warn twice, got %+v", rows)
	}

	write := func(age time.Duration) {
		data, _ := json.Marshal(wip.State{LastSuccess: now.Add(-age).UnixNano()})
		if err := os.WriteFile(filepath.Join(stateDir, "state.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(5 * time.Minute)
	if rows = checkWip(m, now); rows[0].status != statusOK {
		t.Errorf("fresh snapshot should be ok, got %+v", rows[0])
	}
	write(31 * time.Minute)
	if rows = checkWip(m, now); rows[0].status != statusWarn {
		t.Errorf("snapshot older than 3x interval should warn, got %+v", rows[0])
	}

	if err := os.WriteFile(filepath.Join(unitDir, wip.UnitFileName(runtime.GOOS)), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rows = checkWip(m, now); rows[1].status != statusOK {
		t.Errorf("installed daemon should be ok, got %+v", rows[1])
	}
}
