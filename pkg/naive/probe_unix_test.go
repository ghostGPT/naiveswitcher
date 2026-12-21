//go:build unix

package naive

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"naiveswitcher/pkg/common"
)

func TestProbeStartupFailureAndTimeout(t *testing.T) {
	oldBase, oldName := common.BasePath, common.GetNaive()
	common.BasePath = t.TempDir()
	common.SetNaive("test-naive")
	defer func() { common.BasePath = oldBase; common.SetNaive(oldName) }()
	for _, script := range []string{"echo private-key >&2; exit 1", "exec sleep 30"} {
		if err := os.WriteFile(filepath.Join(common.BasePath, common.GetNaive()), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		err := WithProbe(ctx, "https://user:private-key@host.invalid", func(context.Context, *url.URL) error {
			t.Fatal("request before readiness")
			return nil
		})
		cancel()
		if err == nil || strings.Contains(err.Error(), "private-key") {
			t.Fatalf("unsafe error: %v", err)
		}
		if strings.HasPrefix(script, "exec") && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("expected deadline, got %v", err)
		}
	}
}
