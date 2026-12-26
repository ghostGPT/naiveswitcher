package naive

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/log"
)

// Init 初始化 naive，查找最新的本地版本
func Init() error {
	version, err := getLatestLocalNaiveVersion(getNaiveList())
	if err == nil {
		common.SetNaive(version)
	}
	return err
}

// naive version: naiveproxy-v130.0.6723.40-5-mac-x64
func NaiveCmd(state *types.GlobalState, proxy string) (*exec.Cmd, context.CancelFunc, error) {
	ctx, cancel := context.WithCancel(state.AppContext)
	cmd, err := newCommand(ctx, common.UpstreamListenPort(), proxy, common.NaiveConcurrency)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return cmd, cancel, nil
}

func newCommand(ctx context.Context, listen, proxy string, concurrency int) (*exec.Cmd, error) {
	version := common.GetNaive()
	if version == "" {
		return nil, errors.New("no naive found")
	}
	if proxy == "" {
		return nil, errors.New("no proxy found")
	}
	target, rule, err := proxyTarget(proxy)
	if err != nil {
		return nil, err
	}
	args := naiveArgs(listen, target, concurrency)
	if rule != "" {
		args = append(args, rule)
	}
	cmd := exec.CommandContext(ctx, filepath.Join(common.BasePath, version), args...)
	cmd.SysProcAttr = getSysProcAttr()
	return cmd, nil
}

func naiveArgs(listen, proxy string, concurrency int) []string {
	args := []string{"--listen=socks://" + listen, "--proxy=" + proxy}
	if concurrency > 1 {
		args = append(args, "--insecure-concurrency="+strconv.Itoa(concurrency))
	}
	return args
}

// NaiveProxy tags contain a Chromium build and a separate numeric revision.
var versionPattern = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)(?:\.([0-9]+))?-([0-9]+)$`)
var binaryPattern = regexp.MustCompile(`^naiveproxy-(v[0-9.]+-[0-9]+)-([a-zA-Z0-9_]+(?:-[a-zA-Z0-9_]+)*)(?:\.exe)?$`)

type Version [5]uint64

func ParseVersion(tag string) (Version, bool) {
	var v Version
	parts := versionPattern.FindStringSubmatch(tag)
	if parts == nil {
		return v, false
	}
	for i, part := range parts[1:] {
		if part == "" {
			continue
		}
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return Version{}, false
		}
		v[i] = n
	}
	return v, true
}

func (v Version) Compare(other Version) int {
	return slices.Compare(v[:], other[:])
}

func ParseBinary(name string) (Version, string, bool) {
	parts := binaryPattern.FindStringSubmatch(name)
	if parts == nil {
		return Version{}, "", false
	}
	v, ok := ParseVersion(parts[1])
	return v, parts[2], ok
}

func getNaiveList() []string {
	entries, err := os.ReadDir(common.BasePath)
	if err != nil {
		log.DebugF("List naive binaries: %v\n", err)
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.Type().IsRegular() {
			names = append(names, entry.Name())
		}
	}
	return names
}

func getLatestLocalNaiveVersion(names []string) (string, error) {
	var latest string
	var best Version
	for _, name := range names {
		if v, _, ok := ParseBinary(name); ok && (latest == "" || v.Compare(best) > 0) {
			latest, best = name, v
		}
	}
	if latest == "" {
		return "", errors.New("no naive found")
	}
	return latest, nil
}

func AssetUrlToBinaryName(url string) string {
	fileName := path.Base(url)
	if strings.HasSuffix(fileName, ".tar.xz") {
		fileName = strings.TrimSuffix(fileName, ".tar.xz")
	} else {
		fileName = strings.TrimSuffix(fileName, filepath.Ext(fileName))
	}
	return fileName
}
