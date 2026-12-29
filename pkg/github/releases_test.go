package github

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/creativeprojects/go-selfupdate"
)

func TestSelfUpdateUsesCurrentAPIAndVerifiesRedirectedArchive(t *testing.T) {
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	entry, err := writer.Create("naiveswitcher")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write([]byte("verified binary")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	const name = "naiveswitcher_linux_arm64.zip"
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-GitHub-Api-Version") != "" {
			t.Error("API headers reached the download origin")
		}
		w.Write(buf.Bytes())
	}))
	defer cdn.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if versions := r.Header.Values("X-GitHub-Api-Version"); len(versions) != 1 || versions[0] != "2026-03-10" {
			t.Errorf("%s version = %v", r.URL.Path, versions)
		}
		if r.Header.Get("Authorization") != "Bearer local-test" {
			t.Error("missing test authentication")
		}
		switch r.URL.Path {
		case "/repos/example/project/releases":
			fmt.Fprintf(w, `[{"tag_name":"v1.2.3","assets":[{"id":1,"name":"%s"},{"id":2,"name":"checksums.txt"}]}]`, name)
		case "/repos/example/project/releases/assets/1":
			http.Redirect(w, r, cdn.URL+"/archive", http.StatusFound)
		case "/repos/example/project/releases/assets/2":
			fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(buf.Bytes()), name)
		default:
			t.Errorf("unexpected API request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	client, err := newAPIClient(api.URL+"/", "local-test")
	if err != nil {
		t.Fatal(err)
	}
	slug := selfupdate.ParseSlug("example/project")
	up, err := selfupdate.NewUpdater(selfupdate.Config{
		Source: releaseSource{client: client, slug: slug}, OS: "linux", Arch: "arm64",
		Validator: &selfupdate.ChecksumValidator{UniqueFilename: "checksums.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rel, found, err := up.DetectLatest(t.Context(), slug)
	if err != nil || !found || rel.Version() != "1.2.3" {
		t.Fatalf("release: %+v, %v", rel, err)
	}
	target := filepath.Join(t.TempDir(), "naiveswitcher")
	if err := os.WriteFile(target, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := up.UpdateTo(t.Context(), rel, target); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "verified binary" {
		t.Fatalf("installed %q: %v", got, err)
	}
}
