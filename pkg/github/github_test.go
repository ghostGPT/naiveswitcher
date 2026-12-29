package github

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	gh "github.com/google/go-github/v93/github"
	"github.com/ulikunitz/xz"

	"naiveswitcher/pkg/common"
)

func TestGitHubDownloadAssetReplacesExistingBinary(t *testing.T) {
	const payload = "new"
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	if err := tw.WriteHeader(&tar.Header{Name: "naive", Mode: 0o755, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var compressed bytes.Buffer
	xw, err := xz.NewWriter(&compressed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := xw.Write(archive.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := xw.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write(compressed.Bytes())
	}))
	defer server.Close()

	previousBase := common.BasePath
	common.BasePath = t.TempDir()
	defer func() { common.BasePath = previousBase }()
	const name = "naiveproxy-v1.0.0-test"
	path := filepath.Join(common.BasePath, name)
	if err := os.WriteFile(path, []byte("old binary is much longer"), 0o755); err != nil {
		t.Fatal(err)
	}
	release := &NaiveRelease{AssetURL: server.URL + "/" + name + ".tar.xz", Digest: "sha256:wrong"}
	if _, err := GitHubDownloadAsset(context.Background(), release); err == nil {
		t.Fatal("accepted invalid digest")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "old binary is much longer" {
		t.Fatal("replaced original on checksum failure")
	}
	release.Digest = fmt.Sprintf("sha256:%x", sha256.Sum256(compressed.Bytes()))
	gotName, err := GitHubDownloadAsset(context.Background(), release)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if gotName != name || string(got) != payload {
		t.Fatalf("name = %q, content = %q", gotName, got)
	}
}

func TestLatestNaiveReleaseIsReportedNotInstalled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if values := r.Header.Values("X-GitHub-Api-Version"); len(values) != 1 || values[0] != "2026-03-10" {
			t.Errorf("API version = %v", values)
		}
		if r.URL.Path != "/repos/klzgrad/naiveproxy/releases/latest" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"tag_name":"v155.0.1-1","html_url":"https://github.com/klzgrad/naiveproxy/releases/tag/v155.0.1-1","assets":[
			{"name":"naiveproxy-v155.0.1-1-openwrt-aarch64_generic-static.tar.xz","browser_download_url":"https://dl/static"},
			{"name":"naiveproxy-v155.0.1-1-openwrt-aarch64_generic.tar.xz","browser_download_url":"https://dl/dynamic"},
			{"name":"naiveproxy-v155.0.1-1-mac-x64-x64.tar.xz","browser_download_url":"https://dl/mac"}]}`))
	}))
	defer server.Close()
	previous := newClient
	newClient = func() (*gh.Client, error) {
		return newAPIClient(server.URL+"/", "")
	}
	defer func() { newClient = previous }()

	got, err := GitHubCheckGetLatestRelease(context.Background(), "klzgrad", "naiveproxy", "naiveproxy-v154.0.8037.49-5-openwrt-aarch64_generic-static")
	if err != nil || got == nil || got.Tag != "v155.0.1-1" || got.URL != "https://github.com/klzgrad/naiveproxy/releases/tag/v155.0.1-1" {
		t.Fatalf("release = %+v, %v", got, err)
	}
	if got.AssetURL != "https://dl/static" {
		t.Fatalf("static binary got asset %q", got.AssetURL)
	}
	for current, want := range map[string]string{
		"naiveproxy-v154.0.1-1-openwrt-aarch64_generic": "https://dl/dynamic",
		"naiveproxy-v140.0.1-2-mac-x64":                 "https://dl/mac", // older naming falls back to a substring match
		"naiveproxy-v154.0.1-1-win-x64":                 "",
	} {
		got, err := GitHubCheckGetLatestRelease(context.Background(), "klzgrad", "naiveproxy", current)
		if err != nil || got == nil || got.AssetURL != want {
			t.Fatalf("%s: release = %+v, %v; want asset %q", current, got, err, want)
		}
	}
	for _, current := range []string{"naiveproxy-v155.0.1-1-openwrt-aarch64_generic-static", "naiveproxy-v155.0.1-10-linux-x64", "naiveproxy-v156.0.1.1-1-mac-x64"} {
		got, err = GitHubCheckGetLatestRelease(context.Background(), "klzgrad", "naiveproxy", current)
		if err != nil || got != nil {
			t.Fatalf("up-to-date binary reported %+v, %v", got, err)
		}
	}
}

func TestDownloadWindowsAndHTTPError(t *testing.T) {
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	w, err := archive.Create("release/naive.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write([]byte("binary")); err != nil {
		t.Fatal(err)
	}
	if err = archive.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/error.zip" {
			w.WriteHeader(http.StatusNotFound)
		}
		w.Write(data.Bytes())
	}))
	defer server.Close()
	old := common.BasePath
	common.BasePath = t.TempDir()
	defer func() { common.BasePath = old }()
	if _, err := GitHubDownloadAsset(t.Context(), &NaiveRelease{AssetURL: server.URL + "/error.zip"}); err == nil {
		t.Fatal("accepted HTTP error")
	}
	const name = "naiveproxy-v154.0.8037.49-5-win-x64"
	got, err := GitHubDownloadAsset(t.Context(), &NaiveRelease{AssetURL: server.URL + "/" + name + ".zip"})
	if err != nil || got != name+".exe" {
		t.Fatalf("name=%q err=%v", got, err)
	}
	if b, err := os.ReadFile(filepath.Join(common.BasePath, got)); err != nil || string(b) != "binary" {
		t.Fatalf("payload=%s err=%v", b, err)
	}
}
