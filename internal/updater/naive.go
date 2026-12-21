package updater

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/github"
	"naiveswitcher/pkg/log"
	"naiveswitcher/pkg/naive"
)

var (
	ErrNaiveUpToDate = errors.New("naiveproxy is already up to date")

	checkLatestNaive = func(ctx context.Context) (*github.NaiveRelease, error) {
		return github.GitHubCheckGetLatestRelease(ctx, "klzgrad", "naiveproxy", common.GetNaive())
	}
	downloadNaive = github.GitHubDownloadAsset
)

// UpgradeNaive installs the latest naiveproxy on request and restarts on it.
// If the new binary does not start, the previous one is restored. One older
// binary is kept beside the new one so a version that starts but does not
// work can be rolled back by deleting the new file and restarting.
func UpgradeNaive(ctx context.Context, state *types.GlobalState) (string, error) {
	latest, err := checkLatestNaive(ctx)
	if err != nil {
		return "", fmt.Errorf("checking latest naiveproxy: %w", err)
	}
	if latest == nil {
		state.SetNaiveUpdate("", "")
		return "", ErrNaiveUpToDate
	}
	if latest.AssetURL == "" {
		return "", fmt.Errorf("naiveproxy %s has no package for this platform", latest.Tag)
	}
	newNaive, err := downloadNaive(ctx, latest)
	if err != nil {
		return "", fmt.Errorf("downloading naiveproxy %s: %w", latest.Tag, err)
	}

	state.NaiveCmdLock.Lock()
	defer state.NaiveCmdLock.Unlock()
	if err := state.AppContext.Err(); err != nil {
		return "", err
	}
	stopNaiveLocked(state)

	oldNaive := common.GetNaive()
	common.SetNaive(newNaive)
	if err := startNaiveLocked(state); err != nil {
		common.SetNaive(oldNaive)
		if newNaive != oldNaive {
			if removeErr := os.Remove(filepath.Join(common.BasePath, newNaive)); removeErr != nil && !os.IsNotExist(removeErr) {
				err = errors.Join(err, removeErr)
			}
		}
		if restoreErr := startNaiveLocked(state); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restoring %s: %w", oldNaive, restoreErr))
		}
		return "", fmt.Errorf("starting naiveproxy %s: %w", latest.Tag, err)
	}
	state.SetNaiveUpdate("", "")
	removeOlderNaives(newNaive, oldNaive)
	// No process is running when no node has been selected yet.
	log.DebugF("Updated to %s\n", newNaive)
	return latest.Tag, nil
}

// stopNaiveLocked and startNaiveLocked require NaiveCmdLock.
func stopNaiveLocked(state *types.GlobalState) {
	if state.NaiveCmd == nil {
		return
	}
	if state.NaiveCmdCancel != nil {
		state.NaiveCmdCancel()
		state.NaiveCmdCancel = nil
	}
	if state.NaiveCmd.Process != nil {
		naive.KillProcessGroup(state, state.NaiveCmd.Process.Pid)
	}
	state.NaiveCmd = nil
}

func startNaiveLocked(state *types.GlobalState) error {
	server := state.CurrentServer()
	if server == "" {
		// Nothing to run yet; the switcher starts the new binary later.
		return nil
	}
	var err error
	state.NaiveCmd, state.NaiveCmdCancel, err = naive.NaiveCmd(state, server)
	if err != nil {
		state.NaiveCmd, state.NaiveCmdCancel = nil, nil
		return err
	}
	if err := naive.StartProcess(state); err != nil {
		state.NaiveCmdCancel()
		state.NaiveCmd, state.NaiveCmdCancel = nil, nil
		return err
	}
	return nil
}

func removeOlderNaives(keep ...string) {
	entries, err := os.ReadDir(common.BasePath)
	if err != nil {
		log.DebugF("List naive binaries: %v\n", err)
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		_, platform, ok := naive.ParseBinary(name)
		if !entry.Type().IsRegular() || !ok || slices.Contains(keep, name) {
			continue
		}
		if !slices.ContainsFunc(keep, func(kept string) bool { _, p, valid := naive.ParseBinary(kept); return valid && p == platform }) {
			continue
		}
		if err := os.Remove(filepath.Join(common.BasePath, name)); err != nil {
			log.DebugF("Remove old naive %s: %v\n", name, err)
		}
	}
}
