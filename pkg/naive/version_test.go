package naive

import (
	"os"
	"path/filepath"
	"testing"

	"naiveswitcher/pkg/common"
)

func TestLatestLocalNaive(t *testing.T) {
	old := common.BasePath
	common.BasePath = t.TempDir()
	t.Cleanup(func() { common.BasePath = old })
	const newest = "naiveproxy-v154.0.8037.49-10-openwrt-aarch64_generic-static"
	for _, name := range []string{newest, "naiveproxy-v154.0.8037.49-5-linux-arm", "naiveproxy-v154.0.8037.9-99-linux-arm", "naiveproxy-v99.0.0-9-linux-x64", "naiveproxy-v999.0.0-1-new.tmp", "naiveproxy-v999.0.0-1-new.tar.xz", "naiveproxy-backup"} {
		if err := os.WriteFile(filepath.Join(common.BasePath, name), []byte("test"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(common.BasePath, "naiveproxy-v999.0.0-9-linux-x64")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "naiveproxy-v999.0.0-1-linux-arm"), nil, 0755); err != nil {
		t.Fatal(err)
	}
	if got, err := getLatestLocalNaiveVersion(getNaiveList()); err != nil || got != newest {
		t.Fatalf("latest=%q err=%v", got, err)
	}
	if _, suffix, ok := ParseBinary("naiveproxy-v154.0.8037.49-5-win-x64.exe"); !ok || suffix != "win-x64" {
		t.Fatal(suffix)
	}
}
