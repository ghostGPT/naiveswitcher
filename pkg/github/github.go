package github

import (
	"archive/tar"
	"archive/zip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/go-github/v93/github"
	"github.com/ulikunitz/xz"

	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/naive"
)

// newClient is replaceable so tests can serve releases locally.
var newClient = func() (*github.Client, error) { return newAPIClient("", "") }

// NaiveRelease is a newer naiveproxy release than the local binary.
type NaiveRelease struct {
	Tag      string
	URL      string // release page
	Digest   string
	AssetURL string // archive matching the local binary's platform; may be empty
}

// GitHubCheckGetLatestRelease returns nil when currentVersion (the local
// binary name) is at least as recent as the latest release.
func GitHubCheckGetLatestRelease(ctx context.Context, owner string, repo string, currentVersion string) (*NaiveRelease, error) {
	client, err := newClient()
	if err != nil {
		return nil, err
	}
	release, _, err := client.Repositories.GetLatestRelease(ctx, owner, repo)
	if err != nil {
		return nil, err
	}
	tag := release.GetTagName()
	version, ok := naive.ParseVersion(tag)
	if !ok {
		return nil, errors.New("invalid naiveproxy release tag")
	}
	local, suffix, known := naive.ParseBinary(currentVersion)
	if known && local.Compare(version) >= 0 {
		return nil, nil
	}
	latest := &NaiveRelease{Tag: tag, URL: release.GetHTMLURL()}
	if known {
		// Prefer the identical platform name: "openwrt-aarch64_generic" is
		// also a substring of the "-static" package.
		ext := ".tar.xz"
		if strings.HasPrefix(suffix, "win-") {
			ext = ".zip"
		}
		exact := "naiveproxy-" + tag + "-" + suffix + ext
		for _, asset := range release.Assets {
			name := asset.GetName()
			if name == exact {
				latest.AssetURL, latest.Digest = asset.GetBrowserDownloadURL(), asset.GetDigest()
				break
			}
			if latest.AssetURL == "" && strings.HasPrefix(name, "naiveproxy-"+tag+"-"+suffix+"-") && strings.HasSuffix(name, ".tar.xz") {
				latest.AssetURL, latest.Digest = asset.GetBrowserDownloadURL(), asset.GetDigest()
			}
		}
	}
	return latest, nil
}

// GitHubDownloadAsset verifies the downloaded archive before replacing the binary.
func GitHubDownloadAsset(ctx context.Context, release *NaiveRelease) (string, error) {
	binaryName := naive.AssetUrlToBinaryName(release.AssetURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, release.AssetURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("naiveproxy download returned HTTP %d", resp.StatusCode)
	}

	digest := sha256.New()
	body := io.TeeReader(resp.Body, digest)
	out, err := os.CreateTemp(common.BasePath, "naive-*.tmp")
	if err != nil {
		return "", err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	if strings.HasSuffix(release.AssetURL, ".zip") {
		binaryName += ".exe"
		err = extractWindows(body, out)
	} else {
		err = extractNaive(body, out)
	}
	if err != nil {
		return "", err
	}
	// The archive can contain files after the binary.
	if _, err := io.Copy(io.Discard, body); err != nil {
		return "", err
	}
	if release.Digest != "" && release.Digest != fmt.Sprintf("sha256:%x", digest.Sum(nil)) {
		return "", errors.New("naiveproxy archive checksum mismatch")
	}
	if err := out.Chmod(0755); err != nil {
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(out.Name(), filepath.Join(common.BasePath, binaryName)); err != nil {
		return "", err
	}
	return binaryName, nil
}

func extractNaive(body io.Reader, out io.Writer) error {
	reader, err := xz.NewReader(body)
	if err != nil {
		return err
	}
	archive := tar.NewReader(reader)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			return errors.New("no naive found")
		}
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeReg && header.Size > 0 && filepath.Base(header.Name) == "naive" {
			_, err = io.Copy(out, archive)
			return err
		}
	}
}

func extractWindows(body io.Reader, out io.Writer) error {
	// ZIP requires random access. Keep the compressed archive off the heap.
	tmp, err := os.CreateTemp("", "naive-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	size, err := io.Copy(tmp, body)
	if err != nil {
		return err
	}
	archive, err := zip.NewReader(tmp, size)
	if err != nil {
		return err
	}
	for _, file := range archive.File {
		if filepath.Base(file.Name) != "naive.exe" || file.UncompressedSize64 == 0 {
			continue
		}
		src, err := file.Open()
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(out, src)
		return err
	}
	return errors.New("no naive.exe found")
}
