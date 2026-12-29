package updater

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/creativeprojects/go-selfupdate"
	"golang.org/x/mod/semver"

	"naiveswitcher/internal/config"
	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/github"
	"naiveswitcher/pkg/log"
)

var checkSelf = updateSelf

// Updater coalesces requests until both checks have finished.
func Updater(state *types.GlobalState, cfg *config.Config, shutdown context.CancelFunc, signal <-chan struct{}) {
	for {
		select {
		case <-state.AppContext.Done():
			return
		case _, ok := <-signal:
			if !ok {
				return
			}
		}
		ctx, cancel := context.WithTimeout(state.AppContext, time.Minute)
		var checks sync.WaitGroup
		checks.Go(func() {
			// NaiveProxy upgrades remain manual.
			latest, err := checkLatestNaive(ctx)
			if err != nil {
				log.DebugF("Naive update check failed: %v\n", err)
			} else if latest == nil {
				state.SetNaiveUpdate("", "")
			} else {
				state.SetNaiveUpdate(latest.Tag, latest.URL)
			}
		})
		checks.Go(func() {
			updated, err := checkSelf(ctx, cfg)
			if err != nil {
				log.DebugF("NaiveSwitcher update check failed: %v\n", err)
			} else if updated {
				shutdown()
			}
		})
		done := make(chan struct{})
		go func() { checks.Wait(); close(done) }()
	checking:
		for {
			select {
			case <-done:
				cancel()
				break checking
			case _, ok := <-signal:
				if !ok {
					cancel()
					<-done
					return
				}
			case <-ctx.Done():
				cancel()
				<-done
				break checking
			}
		}
	}
}

func newerVersion(current, latest string) bool {
	current = "v" + strings.TrimPrefix(current, "v")
	latest = "v" + strings.TrimPrefix(latest, "v")
	return semver.IsValid(current) && semver.IsValid(latest) && semver.Compare(latest, current) > 0
}

func updateSelf(ctx context.Context, cfg *config.Config) (bool, error) {
	slug := selfupdate.ParseSlug(cfg.UpdateRepo)
	source, err := github.NewReleaseSource(slug)
	if err != nil {
		return false, err
	}
	options := selfupdate.Config{UniversalArch: "all", Source: source}
	if strings.EqualFold(cfg.UpdateRepo, "ghostGPT/naiveswitcher") {
		options.Validator = &selfupdate.ChecksumValidator{UniqueFilename: "checksums.txt"}
	}
	up, err := selfupdate.NewUpdater(options)
	if err != nil {
		return false, err
	}
	latest, found, err := up.DetectLatest(ctx, slug)
	if err != nil || !found {
		return false, err
	}
	if !newerVersion(cfg.Version, latest.Version()) {
		return false, nil
	}
	path, err := selfupdate.ExecutablePath()
	if err != nil {
		return false, err
	}
	if err := up.UpdateTo(ctx, latest, path); err != nil {
		return false, fmt.Errorf("installing %s: %w", latest.Version(), err)
	}
	log.DebugF("NaiveSwitcher updated from %s to %s\n", cfg.Version, latest.Version())
	return true, nil
}
