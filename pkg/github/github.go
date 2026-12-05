package github

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/go-github/v68/github"
	"github.com/ulikunitz/xz"

	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/naive"
)

// newClient is replaceable so tests can serve releases locally.
var newClient = func() *github.Client { return github.NewClient(nil) }

// NaiveRelease is a newer naiveproxy release than the local binary.
type NaiveRelease struct {
	Tag      string
	URL      string // release page
	AssetURL string // archive matching the local binary's platform; may be empty
}

// GitHubCheckGetLatestRelease returns nil when currentVersion (the local
// binary name) already contains the latest release tag.
func GitHubCheckGetLatestRelease(ctx context.Context, owner string, repo string, currentVersion string) (*NaiveRelease, error) {
	client := newClient()
	release, _, err := client.Repositories.GetLatestRelease(ctx, owner, repo)
	if err != nil {
		return nil, err
	}
	tag := release.GetTagName()
	if tag == "" {
		return nil, errors.New("latest release has no tag")
	}
	if strings.Contains(currentVersion, tag) {
		return nil, nil
	}
	latest := &NaiveRelease{Tag: tag, URL: release.GetHTMLURL()}
	if suffix, err := naive.GetNaiveOsArchSuffix(currentVersion); err == nil {
		// Prefer the identical platform name: "openwrt-aarch64_generic" is
		// also a substring of the "-static" package.
		exact := "naiveproxy-" + tag + "-" + suffix + ".tar.xz"
		for _, asset := range release.Assets {
			name := asset.GetName()
			if name == exact {
				latest.AssetURL = asset.GetBrowserDownloadURL()
				break
			}
			if latest.AssetURL == "" && strings.HasPrefix(name, "naiveproxy") && strings.Contains(name, suffix) {
				latest.AssetURL = asset.GetBrowserDownloadURL()
			}
		}
	}
	return latest, nil
}

func GitHubDownloadAsset(ctx context.Context, url string) (string, error) {
	binaryName := naive.AssetUrlToBinaryName(url)

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", err
	}
	req = req.WithContext(ctx)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	uncompressedStream, err := xz.NewReader(resp.Body)
	if err != nil {
		return "", err
	}
	tarReader := tar.NewReader(uncompressedStream)

	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		switch header.Typeflag {
		case tar.TypeReg:
			if filepath.Base(header.Name) != "naive" {
				continue
			}
			outFile, err := os.CreateTemp(common.BasePath, binaryName+"-*.tmp")
			if err != nil {
				return "", err
			}
			defer os.Remove(outFile.Name())
			defer outFile.Close()
			if err := outFile.Chmod(0o755); err != nil {
				return "", err
			}
			if _, err := io.Copy(outFile, tarReader); err != nil {
				return "", err
			}
			if err := outFile.Close(); err != nil {
				return "", err
			}
			target := filepath.Join(common.BasePath, binaryName)
			if err := os.Rename(outFile.Name(), target); err != nil {
				if !os.IsExist(err) {
					return "", err
				}
				if err := os.Remove(target); err != nil {
					return "", err
				}
				if err := os.Rename(outFile.Name(), target); err != nil {
					return "", err
				}
			}
			return binaryName, nil
		}
	}

	return "", errors.New("no naive found")
}
