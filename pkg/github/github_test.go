package github

import (
	"archive/tar"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	gh "github.com/google/go-github/v68/github"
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
	gotName, err := GitHubDownloadAsset(context.Background(), server.URL+"/"+name+".tar.xz")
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
	newClient = func() *gh.Client {
		c := gh.NewClient(nil)
		c.BaseURL, _ = url.Parse(server.URL + "/")
		return c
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
	got, err = GitHubCheckGetLatestRelease(context.Background(), "klzgrad", "naiveproxy", "naiveproxy-v155.0.1-1-openwrt-aarch64_generic-static")
	if err != nil || got != nil {
		t.Fatalf("up-to-date binary reported %+v, %v", got, err)
	}
}
