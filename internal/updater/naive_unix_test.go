//go:build unix

package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/github"
	"naiveswitcher/pkg/switcher"
)

const runningScript = "#!/bin/sh\nexec sleep 30\n"

func upgradeFixture(t *testing.T) *types.GlobalState {
	t.Helper()
	base := t.TempDir()
	for name, content := range map[string]string{
		"naiveproxy-v1.0.0-1-test":  runningScript, // current
		"naiveproxy-v0.9.0-1-test":  runningScript, // older leftover
		"naiveproxy-v1.1.0-1-x.tmp": "partial",
	} {
		if err := os.WriteFile(filepath.Join(base, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldBase, oldNaive := common.BasePath, common.GetNaive()
	oldCheck, oldDownload := checkLatestNaive, downloadNaive
	common.BasePath = base
	common.SetNaive("naiveproxy-v1.0.0-1-test")
	ctx, cancel := context.WithCancel(context.Background())
	state := &types.GlobalState{AppContext: ctx, ServerDownPriority: map[string]int{}}
	if err := switcher.RestartNaive(state, "https://node.example"); err != nil {
		t.Fatal(err)
	}
	state.SetNaiveUpdate("v1.1.0-1", "https://github.com/klzgrad/naiveproxy/releases/tag/v1.1.0-1")
	checkLatestNaive = func(context.Context) (*github.NaiveRelease, error) {
		return &github.NaiveRelease{Tag: "v1.1.0-1", AssetURL: "https://example.invalid/naiveproxy-v1.1.0-1-test.tar.xz"}, nil
	}
	t.Cleanup(func() {
		cancel()
		state.NaiveCmdLock.Lock()
		stopNaiveLocked(state)
		state.NaiveCmdLock.Unlock()
		common.BasePath = oldBase
		common.SetNaive(oldNaive)
		checkLatestNaive, downloadNaive = oldCheck, oldDownload
	})
	return state
}

func exists(name string) bool {
	_, err := os.Stat(filepath.Join(common.BasePath, name))
	return err == nil
}

func TestManualUpgradeRestartsOnNewNaiveAndKeepsPrevious(t *testing.T) {
	state := upgradeFixture(t)
	downloadNaive = func(context.Context, *github.NaiveRelease) (string, error) {
		return "naiveproxy-v1.1.0-1-test", os.WriteFile(filepath.Join(common.BasePath, "naiveproxy-v1.1.0-1-test"), []byte(runningScript), 0o755)
	}
	tag, err := UpgradeNaive(context.Background(), state)
	if err != nil || tag != "v1.1.0-1" {
		t.Fatalf("upgrade = %q, %v", tag, err)
	}
	if common.GetNaive() != "naiveproxy-v1.1.0-1-test" || !state.IsNaiveRunning() {
		t.Fatalf("naive=%s running=%v", common.GetNaive(), state.IsNaiveRunning())
	}
	if filepath.Base(state.NaiveCmd.Path) != "naiveproxy-v1.1.0-1-test" {
		t.Fatalf("running %s", state.NaiveCmd.Path)
	}
	if !exists("naiveproxy-v1.0.0-1-test") || exists("naiveproxy-v0.9.0-1-test") || !exists("naiveproxy-v1.1.0-1-x.tmp") {
		t.Fatal("must keep exactly the previous binary for rollback and leave temp files alone")
	}
	if latest, _ := state.NaiveUpdate(); latest != "" {
		t.Fatalf("update hint not cleared: %q", latest)
	}
}

func TestManualUpgradeRestoresPreviousWhenNewNaiveFailsToStart(t *testing.T) {
	state := upgradeFixture(t)
	downloadNaive = func(context.Context, *github.NaiveRelease) (string, error) {
		// Not executable: starting it fails.
		return "naiveproxy-v1.1.0-1-test", os.WriteFile(filepath.Join(common.BasePath, "naiveproxy-v1.1.0-1-test"), []byte(runningScript), 0o644)
	}
	if _, err := UpgradeNaive(context.Background(), state); err == nil {
		t.Fatal("expected start failure")
	}
	if exists("naiveproxy-v1.1.0-1-test") {
		t.Fatal("failed upgrade would be reselected on restart")
	}
	if common.GetNaive() != "naiveproxy-v1.0.0-1-test" || !state.IsNaiveRunning() || filepath.Base(state.NaiveCmd.Path) != "naiveproxy-v1.0.0-1-test" {
		t.Fatalf("previous naive not restored: naive=%s running=%v", common.GetNaive(), state.IsNaiveRunning())
	}
	if latest, _ := state.NaiveUpdate(); latest != "v1.1.0-1" {
		t.Fatal("failed upgrade must keep the update hint")
	}
}

func TestManualUpgradeLeavesProcessAloneWhenUpToDateOrDownloadFails(t *testing.T) {
	state := upgradeFixture(t)
	pid := state.NaiveCmd.Process.Pid
	downloadNaive = func(context.Context, *github.NaiveRelease) (string, error) { return "", errors.New("network down") }
	if _, err := UpgradeNaive(context.Background(), state); err == nil {
		t.Fatal("expected download failure")
	}
	checkLatestNaive = func(context.Context) (*github.NaiveRelease, error) { return nil, nil }
	if _, err := UpgradeNaive(context.Background(), state); !errors.Is(err, ErrNaiveUpToDate) {
		t.Fatalf("err = %v", err)
	}
	if !state.IsNaiveRunning() || state.NaiveCmd.Process.Pid != pid {
		t.Fatal("naive was restarted without installing anything")
	}
}

func TestManualUpgradeWithoutRunningNodeOnlyInstalls(t *testing.T) {
	state := upgradeFixture(t)
	state.NaiveCmdLock.Lock()
	stopNaiveLocked(state)
	state.NaiveCmdLock.Unlock()
	state.SetCurrentServer("")
	downloadNaive = func(context.Context, *github.NaiveRelease) (string, error) {
		return "naiveproxy-v1.1.0-1-test", os.WriteFile(filepath.Join(common.BasePath, "naiveproxy-v1.1.0-1-test"), []byte(runningScript), 0o755)
	}
	if tag, err := UpgradeNaive(context.Background(), state); err != nil || tag != "v1.1.0-1" {
		t.Fatalf("upgrade = %q, %v", tag, err)
	}
	if common.GetNaive() != "naiveproxy-v1.1.0-1-test" || state.IsNaiveRunning() {
		t.Fatalf("naive=%s running=%v", common.GetNaive(), state.IsNaiveRunning())
	}
}
