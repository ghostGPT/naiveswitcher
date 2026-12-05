package updater

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/blang/semver"
	"github.com/rhysd/go-github-selfupdate/selfupdate"

	"naiveswitcher/internal/config"
	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/github"
	"naiveswitcher/pkg/log"
)

// Updater 处理更新检查
// 注意：此函数在单个 goroutine 中运行，从 signal channel 顺序处理请求
// 使用原子标志避免并发检查，如果正在检查中则跳过新请求
func Updater(state *types.GlobalState, config *config.Config, gracefulShutdown context.CancelFunc, signal <-chan struct{}) {
	for range signal {
		// 检查是否正在更新，如果是则跳过
		if !atomic.CompareAndSwapInt32(&state.Checking, 0, 1) {
			log.DebugF("Already checking for updates, skipping request\n")
			continue
		}

		// 启动 naive 更新检查（异步，避免阻塞）
		go func() {
			defer atomic.StoreInt32(&state.Checking, 0) // 完成后重置标志

			// 检查应用是否正在关闭
			select {
			case <-state.AppContext.Done():
				log.DebugF("Application is shutting down, skipping naive update check\n")
				return
			default:
			}

			// Only report new releases: an automatic upgrade could install a
			// naiveproxy build that does not work with the nodes.
			log.DebugF("Checking for naive update\n")
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			latest, err := github.GitHubCheckGetLatestRelease(ctx, "klzgrad", "naiveproxy", common.GetNaive())
			if err != nil {
				log.DebugF("Error getting latest remote naive version: %v\n", err)
				return
			}
			if latest == nil {
				state.SetNaiveUpdate("", "")
				log.DebugF("No new version\n")
				return
			}
			state.SetNaiveUpdate(latest.Tag, latest.URL)
			log.DebugF("Naive %s is available; not updating automatically\n", latest.Tag)
		}()

		go func() {
			// 检查应用是否正在关闭
			select {
			case <-state.AppContext.Done():
				log.DebugF("Application is shutting down, skipping self-update check\n")
				return
			default:
			}

			log.DebugF("Checking for naiveswitcher self-update from repo: %s\n", config.UpdateRepo)
			v := semver.MustParse(config.Version)
			log.DebugF("Current naiveswitcher version: %s\n", config.Version)

			latest, err := selfupdate.UpdateSelf(v, config.UpdateRepo)
			if err != nil {
				log.DebugF("NaiveSwitcher update check failed: %v\n", err)
				return
			}

			// 检查返回值
			if latest == nil {
				log.DebugF("No naiveswitcher update information from GitHub\n")
				return
			}

			log.DebugF("NaiveSwitcher version comparison - Current: %s, GitHub latest: %s\n", v, latest.Version)

			if latest.Version.LTE(v) {
				log.DebugF("NaiveSwitcher is up to date (current: %s >= latest: %s)\n", config.Version, latest.Version)
			} else {
				log.DebugF("NaiveSwitcher updated from %s to %s\n", config.Version, latest.Version)
				log.DebugF("Release notes:\n%s\n", latest.ReleaseNotes)
				log.DebugF("Triggering graceful shutdown for restart...\n")
				gracefulShutdown()
			}
		}()
	}
}
